package ingress

import (
	"context"
	"fmt"
	"regexp"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/shared_constants"
	"sort"
	"strings"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/k8s"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	defaultGroupOrder  int32 = 0
	minGroupOrder      int32 = -1000
	maxGroupOder       int32 = 1000
	maxGroupNameLength int   = 63
)

var (
	// groupName must consist of lower case alphanumeric characters, '-' or '.', and must start and end with an alphanumeric character.
	// groupName must be no more than 63 character.
	groupNameRegex = regexp.MustCompile("^([a-z0-9][-a-z0-9.]*)?[a-z0-9]$")

	// err represents that ingress group is invalid.
	errInvalidIngressGroup = errors.New("invalid ingress group")
)

// GroupLoader loads Ingress groups.
type GroupLoader interface {
	// Load returns an Ingress group given groupID.
	Load(ctx context.Context, groupID GroupID) (Group, error)

	// LoadGroupIDIfAny loads the groupID for Ingress if Ingress belong to any IngressGroup.
	// Ingresses that is not managed by this controller or in deletion state won't have a groupID.
	// An Ingress whose namespace is being deleted is in deletion state as well.
	LoadGroupIDIfAny(ctx context.Context, ing *networking.Ingress) (*GroupID, error)

	// LoadGroupIDsPendingFinalization returns groupIDs that have associated finalizer on Ingress.
	LoadGroupIDsPendingFinalization(ctx context.Context, ing *networking.Ingress) []GroupID
}

// NewDefaultGroupLoader constructs new GroupLoader instance.
func NewDefaultGroupLoader(client client.Client, eventRecorder record.EventRecorder, annotationParser annotations.Parser, classLoader ClassLoader, classAnnotationMatcher ClassAnnotationMatcher, manageIngressesWithoutIngressClass bool) *defaultGroupLoader {
	return &defaultGroupLoader{
		client:           client,
		eventRecorder:    eventRecorder,
		annotationParser: annotationParser,

		classLoader:                        classLoader,
		classAnnotationMatcher:             classAnnotationMatcher,
		manageIngressesWithoutIngressClass: manageIngressesWithoutIngressClass,
	}
}

var _ GroupLoader = (*defaultGroupLoader)(nil)

// default implementation for GroupLoader
type defaultGroupLoader struct {
	client           client.Client
	eventRecorder    record.EventRecorder
	annotationParser annotations.Parser

	// classLoader loads IngressClass configurations for Ingress.
	classLoader ClassLoader

	// classAnnotationMatcher checks whether ingresses with "kubernetes.io/ingress.class" annotation should be managed.
	classAnnotationMatcher ClassAnnotationMatcher

	// manageIngressesWithoutIngressClass specifies whether ingresses without "kubernetes.io/ingress.class" annotation
	// and "spec.ingressClassName" should be managed or not.
	manageIngressesWithoutIngressClass bool
}

func (m *defaultGroupLoader) Load(ctx context.Context, groupID GroupID) (Group, error) {
	ingList := &networking.IngressList{}
	if err := m.client.List(ctx, ingList); err != nil {
		return Group{}, err
	}
	var members []ClassifiedIngress
	var inactiveMembers []*networking.Ingress
	for index := range ingList.Items {
		ing := &ingList.Items[index]
		membershipType, classifiedIng, err := m.checkGroupMembershipType(ctx, groupID, ing)
		if err != nil {
			return Group{}, errors.Wrapf(err, "Ingress: %v", k8s.NamespacedName(ing))
		}
		switch membershipType {
		case groupMembershipTypeActiveMember:
			members = append(members, classifiedIng)
		case groupMembershipTypeInactiveMember:
			inactiveMembers = append(inactiveMembers, ing)
		}
	}

	// A departing Ingress with deletion protection enabled stays in the group while the group has other
	// active members, so it doesn't block them. When it is the last member, removing it would delete the
	// load balancer, so it stays inactive and the model builder refuses to delete it.
	var deletionProtectedMembers []*networking.Ingress
	if len(members) > 0 {
		var remainingInactiveMembers []*networking.Ingress
		for _, ing := range inactiveMembers {
			classifiedIng, held, err := m.holdForDeletionProtection(ctx, groupID, ing)
			if err != nil {
				return Group{}, errors.Wrapf(err, "Ingress: %v", k8s.NamespacedName(ing))
			}
			if held {
				members = append(members, classifiedIng)
				deletionProtectedMembers = append(deletionProtectedMembers, ing)
			} else {
				remainingInactiveMembers = append(remainingInactiveMembers, ing)
			}
		}
		inactiveMembers = remainingInactiveMembers
	}

	sortedMembers, err := m.sortGroupMembers(members)
	if err != nil {
		return Group{}, err
	}

	return Group{
		ID:                       groupID,
		Members:                  sortedMembers,
		InactiveMembers:          inactiveMembers,
		DeletionProtectedMembers: deletionProtectedMembers,
	}, nil
}

// holdForDeletionProtection reports whether an inactive member must stay in the group because it has a
// deletionTimestamp and deletion protection enabled, and would otherwise still belong to this group.
//
// An Ingress whose namespace is terminating is not held: the namespace controller deletes its
// TargetGroupBindings, and the API server rejects recreating them, which would fail the whole group.
// A deletion protection value that can't be parsed, an invalid IngressClass or group name, or a different
// group are not held either, so the model builder handles the Ingress as before.
func (m *defaultGroupLoader) holdForDeletionProtection(ctx context.Context, groupID GroupID, ing *networking.Ingress) (ClassifiedIngress, bool, error) {
	if ing.DeletionTimestamp.IsZero() {
		return ClassifiedIngress{}, false, nil
	}
	namespaceTerminating, err := isIngressNamespaceTerminating(ctx, m.client, ing)
	if err != nil || namespaceTerminating {
		return ClassifiedIngress{}, false, err
	}
	if enabled, err := isDeletionProtectionEnabled(m.annotationParser, ing); err != nil || !enabled {
		return ClassifiedIngress{}, false, nil
	}
	classifiedIng, matchesIngressClass, err := m.classifyIngress(ctx, ing)
	if err != nil {
		if errors.Is(err, ErrInvalidIngressClass) {
			return ClassifiedIngress{}, false, nil
		}
		return ClassifiedIngress{}, false, err
	}
	if !matchesIngressClass {
		return ClassifiedIngress{}, false, nil
	}
	ingGroupID, err := m.loadGroupID(classifiedIng)
	if err != nil {
		if errors.Is(err, errInvalidIngressGroup) {
			return ClassifiedIngress{}, false, nil
		}
		return ClassifiedIngress{}, false, err
	}
	return classifiedIng, ingGroupID == groupID, nil
}

func (m *defaultGroupLoader) LoadGroupIDIfAny(ctx context.Context, ing *networking.Ingress) (*GroupID, error) {
	_, groupID, err := m.loadGroupIDIfAnyHelper(ctx, ing)
	return groupID, err
}

func (m *defaultGroupLoader) LoadGroupIDsPendingFinalization(_ context.Context, ing *networking.Ingress) []GroupID {
	var groupIDs []GroupID
	for _, finalizer := range ing.GetFinalizers() {
		if finalizer == shared_constants.ImplicitGroupFinalizer {
			groupIDs = append(groupIDs, NewGroupIDForImplicitGroup(k8s.NamespacedName(ing)))
		} else if strings.HasPrefix(finalizer, shared_constants.ExplicitGroupFinalizerPrefix) {
			groupName := finalizer[len(shared_constants.ExplicitGroupFinalizerPrefix):]
			groupIDs = append(groupIDs, NewGroupIDForExplicitGroup(groupName))
		}
	}
	return groupIDs
}

type groupMembershipType int

const (
	groupMembershipTypeNone = iota
	groupMembershipTypeActiveMember
	groupMembershipTypeInactiveMember
)

// checkGroupMembership checks whether specified Ingress is members of specific IngressGroup.
// If it's active group member, a valid ClassifiedIngress will be returned as well.
func (m *defaultGroupLoader) checkGroupMembershipType(ctx context.Context, groupID GroupID, ing *networking.Ingress) (groupMembershipType, ClassifiedIngress, error) {
	groupFinalizer := buildGroupFinalizer(groupID)
	hasGroupFinalizer := m.containsGroupFinalizer(groupID, groupFinalizer, ing)
	classifiedIng, ingGroupID, err := m.loadGroupIDIfAnyHelper(ctx, ing)
	if err != nil {
		// tolerate ErrInvalidIngressClass for Ingresses that hasn't belongs to the group yet.
		// for Ingresses that was belongs to the group, we error out to avoid remove the Ingress from IngressGroup since the IngressClass might be accidentally modified.
		// see https://github.com/kubernetes-sigs/aws-load-balancer-controller/issues/2731
		if errors.Is(err, ErrInvalidIngressClass) {
			if hasGroupFinalizer {
				return groupMembershipTypeNone, ClassifiedIngress{}, errors.Wrapf(err, "Ingress has invalid IngressClass configuration")
			}
			return groupMembershipTypeNone, ClassifiedIngress{}, nil
		}

		// tolerate errInvalidIngressGroup error since an Ingress with a wrong IngressGroup name means to leave the IngressGroup anyway.
		if errors.Is(err, errInvalidIngressGroup) {
			if hasGroupFinalizer {
				return groupMembershipTypeInactiveMember, ClassifiedIngress{}, nil
			}
			return groupMembershipTypeNone, ClassifiedIngress{}, nil
		}
		return groupMembershipTypeNone, ClassifiedIngress{}, err
	}

	if ingGroupID != nil && *ingGroupID == groupID {
		return groupMembershipTypeActiveMember, classifiedIng, nil
	} else if hasGroupFinalizer {
		return groupMembershipTypeInactiveMember, ClassifiedIngress{}, nil
	}
	return groupMembershipTypeNone, ClassifiedIngress{}, nil
}

// loadGroupIDIfAnyHelper loads the groupID for Ingress if Ingress belong to any IngressGroup, along with the ClassifiedIngress object.
func (m *defaultGroupLoader) loadGroupIDIfAnyHelper(ctx context.Context, ing *networking.Ingress) (ClassifiedIngress, *GroupID, error) {
	// An Ingress no longer belongs to any IngressGroup when it, or its namespace, is being deleted.
	beingDeleted, err := isIngressBeingDeleted(ctx, m.client, ing)
	if err != nil {
		return ClassifiedIngress{}, nil, err
	}
	if beingDeleted {
		return ClassifiedIngress{}, nil, nil
	}
	classifiedIngress, matchesIngressClass, err := m.classifyIngress(ctx, ing)
	if err != nil {
		return ClassifiedIngress{}, nil, err
	}
	if !matchesIngressClass {
		return ClassifiedIngress{}, nil, nil
	}

	groupID, err := m.loadGroupID(classifiedIngress)
	if err != nil {
		return ClassifiedIngress{}, nil, err
	}
	return classifiedIngress, &groupID, nil
}

// isIngressBeingDeleted checks whether the Ingress has a deletionTimestamp or its namespace is being deleted.
// For a terminating namespace, the namespace controller deletes the Ingress later. Until then, the API server
// rejects any new object in that namespace, such as a TargetGroupBinding.
func isIngressBeingDeleted(ctx context.Context, k8sClient client.Client, ing *networking.Ingress) (bool, error) {
	if !ing.DeletionTimestamp.IsZero() {
		return true, nil
	}
	return isIngressNamespaceTerminating(ctx, k8sClient, ing)
}

// isIngressNamespaceTerminating checks whether the namespace of the Ingress is being deleted.
// It uses the condition of NamespaceLifecycle admission, which rejects new objects in a namespace
// whose phase is Terminating. A namespace that is not found is treated as not terminating.
func isIngressNamespaceTerminating(ctx context.Context, k8sClient client.Client, ing *networking.Ingress) (bool, error) {
	ns := &corev1.Namespace{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: ing.Namespace}, ns); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if ns.Status.Phase != corev1.NamespaceTerminating {
		return false, nil
	}
	// The Namespace cache can lag behind the Ingress cache. An Ingress created after the cached
	// namespace started terminating belongs to a newer namespace with the same name.
	if ns.DeletionTimestamp != nil && ing.CreationTimestamp.After(ns.DeletionTimestamp.Time) {
		return false, nil
	}
	return true, nil
}

// classifyIngress will classify the Ingress resource and returns whether it should be managed by this controller, along with the ClassifiedIngress object.
func (m *defaultGroupLoader) classifyIngress(ctx context.Context, ing *networking.Ingress) (ClassifiedIngress, bool, error) {
	// the "kubernetes.io/ingress.class" annotation takes higher priority than "ingressClassName" field
	if ingClassAnnotation, exists := ing.Annotations[annotations.IngressClass]; exists {
		if matchesIngressClass := m.classAnnotationMatcher.Matches(ingClassAnnotation); matchesIngressClass {
			return ClassifiedIngress{
				Ing:            ing,
				IngClassConfig: ClassConfiguration{},
			}, true, nil
		}
		return ClassifiedIngress{
			Ing:            ing,
			IngClassConfig: ClassConfiguration{},
		}, false, nil
	}

	ingClassConfig, err := m.classLoader.Load(ctx, ing)
	if err != nil {
		return ClassifiedIngress{
			Ing:            ing,
			IngClassConfig: ClassConfiguration{},
		}, false, err
	}

	if ingClassConfig.IngClass != nil {
		return ClassifiedIngress{
			Ing:            ing,
			IngClassConfig: ingClassConfig,
		}, ingClassConfig.IngClass.Spec.Controller == IngressClassControllerALB, nil
	}

	return ClassifiedIngress{
		Ing:            ing,
		IngClassConfig: ingClassConfig,
	}, m.manageIngressesWithoutIngressClass, nil
}

// loadGroupID loads the groupID for classified Ingress.
func (m *defaultGroupLoader) loadGroupID(classifiedIng ClassifiedIngress) (GroupID, error) {
	// the "group" settings in associated IngClassParams takes higher priority than "group.name" annotation on Ingresses.
	if classifiedIng.IngClassConfig.IngClassParams != nil && classifiedIng.IngClassConfig.IngClassParams.Spec.Group != nil {
		groupName := classifiedIng.IngClassConfig.IngClassParams.Spec.Group.Name
		if err := validateGroupName(groupName); err != nil {
			return GroupID{}, fmt.Errorf("%w: %v", errInvalidIngressGroup, err.Error())
		}
		groupID := NewGroupIDForExplicitGroup(groupName)
		return groupID, nil
	}

	groupName := ""
	if exists := m.annotationParser.ParseStringAnnotation(annotations.IngressSuffixGroupName, &groupName, classifiedIng.Ing.Annotations); exists {
		if err := validateGroupName(groupName); err != nil {
			return GroupID{}, fmt.Errorf("%w: %v", errInvalidIngressGroup, err.Error())
		}
		groupID := NewGroupIDForExplicitGroup(groupName)
		return groupID, nil
	}

	groupID := NewGroupIDForImplicitGroup(k8s.NamespacedName(classifiedIng.Ing))
	return groupID, nil
}

func (m *defaultGroupLoader) containsGroupFinalizer(groupID GroupID, finalizer string, ing *networking.Ingress) bool {
	if groupID.IsExplicit() {
		return k8s.HasFinalizer(ing, finalizer)
	}

	ingImplicitGroupID := NewGroupIDForImplicitGroup(k8s.NamespacedName(ing))
	return ingImplicitGroupID == groupID && k8s.HasFinalizer(ing, finalizer)
}

type groupMemberWithOrder struct {
	member ClassifiedIngress
	order  int32
}

// sortGroupMembers will sort Ingresses within Ingress group in ascending order.
// the order for an ingress can be set as below:
// * explicit denote the order via "group.order" annotation.
// * implicit denote the order of ${defaultGroupOrder}.
// If two Ingress are of same order, they are sorted by lexical order of their full-qualified name.
func (m *defaultGroupLoader) sortGroupMembers(members []ClassifiedIngress) ([]ClassifiedIngress, error) {
	if len(members) == 0 {
		return nil, nil
	}

	groupMemberWithOrderList := make([]groupMemberWithOrder, 0, len(members))
	for _, member := range members {
		var order = defaultGroupOrder
		exists, err := m.annotationParser.ParseInt32Annotation(annotations.IngressSuffixGroupOrder, &order, member.Ing.Annotations)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to load Ingress group order for ingress: %v", k8s.NamespacedName(member.Ing))
		}
		if exists {
			if order < minGroupOrder || order > maxGroupOder {
				return nil, errors.Errorf("explicit Ingress group order must be within [%v:%v], Ingress: %v, order: %v",
					minGroupOrder, maxGroupOder, k8s.NamespacedName(member.Ing), order)
			}
		}

		groupMemberWithOrderList = append(groupMemberWithOrderList, groupMemberWithOrder{member: member, order: order})
	}

	sort.Slice(groupMemberWithOrderList, func(i, j int) bool {
		orderI := groupMemberWithOrderList[i].order
		orderJ := groupMemberWithOrderList[j].order
		if orderI != orderJ {
			return orderI < orderJ
		}

		nameI := k8s.NamespacedName(groupMemberWithOrderList[i].member.Ing).String()
		nameJ := k8s.NamespacedName(groupMemberWithOrderList[j].member.Ing).String()
		return nameI < nameJ
	})

	sortedMembers := make([]ClassifiedIngress, 0, len(groupMemberWithOrderList))
	for _, item := range groupMemberWithOrderList {
		sortedMembers = append(sortedMembers, item.member)
	}
	return sortedMembers, nil
}

// validateGroupName validates whether Ingress group name is valid
func validateGroupName(groupName string) error {
	if !groupNameRegex.MatchString(groupName) {
		return errors.New("groupName must consist of lower case alphanumeric characters, '-' or '.', and must start and end with an alphanumeric character")
	}
	if len(groupName) > maxGroupNameLength {
		return errors.Errorf("groupName must be no more than %v characters", maxGroupNameLength)
	}
	return nil
}
