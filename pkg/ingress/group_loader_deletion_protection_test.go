package ingress

import (
	"context"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	elbv2api "sigs.k8s.io/aws-load-balancer-controller/v3/apis/elbv2/v1beta1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/annotations"
	testclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_defaultGroupLoader_Load_deletionProtection(t *testing.T) {
	groupID := GroupID{Name: "demo"}
	ingClass := &networking.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: "alb"},
		Spec:       networking.IngressClassSpec{Controller: "ingress.k8s.aws/alb"},
	}

	type ingSpec struct {
		name      string
		namespace string
		group     string
		order     string
		deleting  bool
		lbAttrs   string
		finalizer bool
	}
	newIng := func(s ingSpec) *networking.Ingress {
		ns := "ing-ns"
		if s.namespace != "" {
			ns = s.namespace
		}
		ing := &networking.Ingress{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   ns,
				Name:        s.name,
				Annotations: map[string]string{"alb.ingress.kubernetes.io/group.name": s.group},
			},
			Spec: networking.IngressSpec{IngressClassName: awssdk.String(ingClass.Name)},
		}
		if s.order != "" {
			ing.Annotations["alb.ingress.kubernetes.io/group.order"] = s.order
		}
		if s.lbAttrs != "" {
			ing.Annotations["alb.ingress.kubernetes.io/load-balancer-attributes"] = s.lbAttrs
		}
		if s.finalizer || s.deleting {
			ing.Finalizers = []string{buildGroupFinalizer(groupID)}
		}
		if s.deleting {
			ing.Annotations["unit-test/delete"] = "true"
		}
		return ing
	}
	const protected = "deletion_protection.enabled=true"

	tests := []struct {
		name                 string
		terminatingNamespace string
		ings                 []ingSpec
		wantMembers          []string
		wantInactive         []string
		wantProtected        []string
		wantMembersInOrder   bool
	}{
		{
			name: "protected member being deleted stays while other members remain",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: protected},
				{name: "app-b", group: "demo", finalizer: true, lbAttrs: protected},
			},
			wantMembers:   []string{"app-a", "app-b"},
			wantProtected: []string{"app-a"},
		},
		{
			name: "protected member being deleted is the last member",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: protected},
			},
			wantInactive: []string{"app-a"},
		},
		{
			name: "all remaining members are protected and being deleted",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: protected},
				{name: "app-c", group: "demo", deleting: true, lbAttrs: protected},
			},
			wantInactive: []string{"app-a", "app-c"},
		},
		{
			name: "member being deleted without deletion protection leaves the group",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true},
				{name: "app-b", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name: "deletion protection explicitly disabled leaves the group",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: "deletion_protection.enabled=false"},
				{name: "app-b", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name: "invalid deletion protection value is left to the model builder",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: "deletion_protection.enabled=maybe"},
				{name: "app-b", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name: "protected member being deleted that moved to another group is not held",
			ings: []ingSpec{
				{name: "app-a", group: "other", deleting: true, lbAttrs: protected},
				{name: "app-b", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name:                 "protected member in a terminating namespace is not held",
			terminatingNamespace: "ing-ns",
			ings: []ingSpec{
				{name: "app-a", group: "demo", finalizer: true, lbAttrs: protected},
				{name: "app-b", namespace: "other-ns", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name:                 "protected member being deleted in a terminating namespace is not held",
			terminatingNamespace: "ing-ns",
			ings: []ingSpec{
				{name: "app-a", group: "demo", deleting: true, lbAttrs: protected},
				{name: "app-b", namespace: "other-ns", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
		{
			name: "held member keeps its group order",
			ings: []ingSpec{
				{name: "app-b", group: "demo", order: "10", finalizer: true},
				{name: "app-a", group: "demo", order: "-5", deleting: true, lbAttrs: protected},
			},
			wantMembers:        []string{"app-a", "app-b"},
			wantProtected:      []string{"app-a"},
			wantMembersInOrder: true,
		},
		{
			name: "protected member that left the group without being deleted is not held",
			ings: []ingSpec{
				{name: "app-a", group: "other", finalizer: true, lbAttrs: protected},
				{name: "app-b", group: "demo", finalizer: true},
			},
			wantMembers:  []string{"app-b"},
			wantInactive: []string{"app-a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sSchema := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(k8sSchema))
			require.NoError(t, elbv2api.AddToScheme(k8sSchema))
			k8sClient := testclient.NewClientBuilder().WithScheme(k8sSchema).Build()
			require.NoError(t, k8sClient.Create(context.Background(), ingClass.DeepCopy()))
			if tt.terminatingNamespace != "" {
				require.NoError(t, k8sClient.Create(context.Background(), &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: tt.terminatingNamespace},
					Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
				}))
			}
			for _, s := range tt.ings {
				ing := newIng(s)
				require.NoError(t, k8sClient.Create(context.Background(), ing.DeepCopy()))
				if s.deleting {
					require.NoError(t, k8sClient.Delete(context.Background(), ing.DeepCopy()))
				}
			}
			m := &defaultGroupLoader{
				client:                 k8sClient,
				annotationParser:       annotations.NewSuffixAnnotationParser("alb.ingress.kubernetes.io"),
				classLoader:            NewDefaultClassLoader(k8sClient, true),
				classAnnotationMatcher: NewDefaultClassAnnotationMatcher("alb"),
			}

			got, err := m.Load(context.Background(), groupID)
			require.NoError(t, err)

			var members, inactive, protectedNames []string
			for _, member := range got.Members {
				members = append(members, member.Ing.Name)
			}
			for _, ing := range got.InactiveMembers {
				inactive = append(inactive, ing.Name)
			}
			for _, ing := range got.DeletionProtectedMembers {
				protectedNames = append(protectedNames, ing.Name)
				assert.False(t, ing.DeletionTimestamp.IsZero(), "held member %s must be one that is being deleted", ing.Name)
			}
			if tt.wantMembersInOrder {
				assert.Equal(t, tt.wantMembers, members, "members in group order")
			}
			assert.ElementsMatch(t, tt.wantMembers, members, "members")
			assert.ElementsMatch(t, tt.wantInactive, inactive, "inactive members")
			assert.ElementsMatch(t, tt.wantProtected, protectedNames, "deletion-protected members")
		})
	}
}
