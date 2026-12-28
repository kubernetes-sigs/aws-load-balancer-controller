package elbv2

import (
	"context"

	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
)

const (
	// ResourceCountListeners is the number of listeners on a load balancer.
	ResourceCountListeners = "listeners"
	// ResourceCountRules is the number of listener rules on a load balancer, excluding default rules.
	ResourceCountRules = "rules"
	// ResourceCountUniqueTargetGroups is the number of distinct target groups that the listeners and
	// listener rules of a load balancer forward to.
	ResourceCountUniqueTargetGroups = "unique_target_groups"
)

// LoadBalancerResourceCounts is the number of resources a load balancer uses in the desired model.
// These are the resources that count against the per load balancer ELB quotas.
type LoadBalancerResourceCounts struct {
	Listeners          int
	Rules              int
	UniqueTargetGroups int
}

// ByResource returns the counts keyed by resource name.
func (c LoadBalancerResourceCounts) ByResource() map[string]int {
	return map[string]int{
		ResourceCountListeners:          c.Listeners,
		ResourceCountRules:              c.Rules,
		ResourceCountUniqueTargetGroups: c.UniqueTargetGroups,
	}
}

// targetGroupKey identifies a target group referenced by an action. A target group in the stack is
// identified by its resource, a target group outside the stack by its ARN.
type targetGroupKey struct {
	resource core.Resource
	arn      string
}

// CountLoadBalancerResources counts the listeners, listener rules and unique target groups that lb
// uses in stack. Resources of other load balancers in the same stack are not counted.
//
// A target group in the stack is counted twice if an action also refers to it by a literal ARN,
// because the ARN of a target group in the stack is not known until it is deployed.
func CountLoadBalancerResources(ctx context.Context, stack core.Stack, lb *LoadBalancer) (LoadBalancerResourceCounts, error) {
	var listeners []*Listener
	if err := stack.ListResources(&listeners); err != nil {
		return LoadBalancerResourceCounts{}, err
	}
	var rules []*ListenerRule
	if err := stack.ListResources(&rules); err != nil {
		return LoadBalancerResourceCounts{}, err
	}

	counts := LoadBalancerResourceCounts{}
	targetGroups := make(map[targetGroupKey]struct{})
	lbListeners := make(map[core.Resource]struct{})
	for _, ls := range listeners {
		if !tokenDependsOn(ls.Spec.LoadBalancerARN, lb) {
			continue
		}
		lbListeners[ls] = struct{}{}
		counts.Listeners++
		if err := collectTargetGroups(ctx, ls.Spec.DefaultActions, targetGroups); err != nil {
			return LoadBalancerResourceCounts{}, err
		}
	}
	for _, lr := range rules {
		if !tokenDependsOnAny(lr.Spec.ListenerARN, lbListeners) {
			continue
		}
		counts.Rules++
		if err := collectTargetGroups(ctx, lr.Spec.Actions, targetGroups); err != nil {
			return LoadBalancerResourceCounts{}, err
		}
	}
	counts.UniqueTargetGroups = len(targetGroups)
	return counts, nil
}

func collectTargetGroups(ctx context.Context, actions []Action, targetGroups map[targetGroupKey]struct{}) error {
	for _, action := range actions {
		if action.ForwardConfig == nil {
			continue
		}
		for _, tgt := range action.ForwardConfig.TargetGroups {
			if tgt.TargetGroupARN == nil {
				continue
			}
			if deps := tgt.TargetGroupARN.Dependencies(); len(deps) > 0 {
				targetGroups[targetGroupKey{resource: deps[0]}] = struct{}{}
				continue
			}
			arn, err := tgt.TargetGroupARN.Resolve(ctx)
			if err != nil {
				return err
			}
			targetGroups[targetGroupKey{arn: arn}] = struct{}{}
		}
	}
	return nil
}

func tokenDependsOn(token core.StringToken, res core.Resource) bool {
	if token == nil {
		return false
	}
	for _, dep := range token.Dependencies() {
		if dep == res {
			return true
		}
	}
	return false
}

func tokenDependsOnAny(token core.StringToken, resources map[core.Resource]struct{}) bool {
	if token == nil {
		return false
	}
	for _, dep := range token.Dependencies() {
		if _, ok := resources[dep]; ok {
			return true
		}
	}
	return false
}
