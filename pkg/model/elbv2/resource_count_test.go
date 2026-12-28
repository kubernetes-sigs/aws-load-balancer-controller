package elbv2

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/model/core"
)

func forwardAction(tgARNs ...core.StringToken) Action {
	var tuples []TargetGroupTuple
	for _, tgARN := range tgARNs {
		tuples = append(tuples, TargetGroupTuple{TargetGroupARN: tgARN})
	}
	return Action{
		Type:          ActionTypeForward,
		ForwardConfig: &ForwardActionConfig{TargetGroups: tuples},
	}
}

func TestCountLoadBalancerResources(t *testing.T) {
	tests := []struct {
		name  string
		build func(stack core.Stack) *LoadBalancer
		want  LoadBalancerResourceCounts
	}{
		{
			name: "load balancer without listeners",
			build: func(stack core.Stack) *LoadBalancer {
				return NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
			},
			want: LoadBalancerResourceCounts{},
		},
		{
			name: "listener default action forwards to a target group",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				tg := NewTargetGroup(stack, "tg-1", TargetGroupSpec{})
				NewListener(stack, "80", ListenerSpec{
					LoadBalancerARN: lb.LoadBalancerARN(),
					DefaultActions:  []Action{forwardAction(tg.TargetGroupARN())},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 1, Rules: 0, UniqueTargetGroups: 1},
		},
		{
			name: "actions without a forward config are not counted as target groups",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				ls := NewListener(stack, "80", ListenerSpec{
					LoadBalancerARN: lb.LoadBalancerARN(),
					DefaultActions:  []Action{{Type: ActionTypeFixedResponse}},
				})
				NewListenerRule(stack, "80:1", ListenerRuleSpec{
					ListenerARN: ls.ListenerARN(),
					Actions:     []Action{{Type: ActionTypeRedirect}},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 1, Rules: 1, UniqueTargetGroups: 0},
		},
		{
			name: "weighted forward counts every target group",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				ls := NewListener(stack, "80", ListenerSpec{LoadBalancerARN: lb.LoadBalancerARN()})
				tg1 := NewTargetGroup(stack, "tg-1", TargetGroupSpec{})
				tg2 := NewTargetGroup(stack, "tg-2", TargetGroupSpec{})
				tg3 := NewTargetGroup(stack, "tg-3", TargetGroupSpec{})
				NewListenerRule(stack, "80:1", ListenerRuleSpec{
					ListenerARN: ls.ListenerARN(),
					Actions:     []Action{forwardAction(tg1.TargetGroupARN(), tg2.TargetGroupARN(), tg3.TargetGroupARN())},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 1, Rules: 1, UniqueTargetGroups: 3},
		},
		{
			name: "a target group shared by rules and listeners is counted once",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				tg1 := NewTargetGroup(stack, "tg-1", TargetGroupSpec{})
				tg2 := NewTargetGroup(stack, "tg-2", TargetGroupSpec{})
				ls80 := NewListener(stack, "80", ListenerSpec{
					LoadBalancerARN: lb.LoadBalancerARN(),
					DefaultActions:  []Action{forwardAction(tg1.TargetGroupARN())},
				})
				ls443 := NewListener(stack, "443", ListenerSpec{
					LoadBalancerARN: lb.LoadBalancerARN(),
					DefaultActions:  []Action{forwardAction(tg1.TargetGroupARN())},
				})
				NewListenerRule(stack, "80:1", ListenerRuleSpec{
					ListenerARN: ls80.ListenerARN(),
					Actions:     []Action{forwardAction(tg1.TargetGroupARN())},
				})
				NewListenerRule(stack, "443:1", ListenerRuleSpec{
					ListenerARN: ls443.ListenerARN(),
					Actions:     []Action{forwardAction(tg1.TargetGroupARN(), tg2.TargetGroupARN())},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 2, Rules: 2, UniqueTargetGroups: 2},
		},
		{
			name: "target groups outside the stack are counted by ARN",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				ls := NewListener(stack, "80", ListenerSpec{LoadBalancerARN: lb.LoadBalancerARN()})
				tg := NewTargetGroup(stack, "tg-1", TargetGroupSpec{})
				NewListenerRule(stack, "80:1", ListenerRuleSpec{
					ListenerARN: ls.ListenerARN(),
					Actions:     []Action{forwardAction(tg.TargetGroupARN(), core.LiteralStringToken("arn:external-1"))},
				})
				NewListenerRule(stack, "80:2", ListenerRuleSpec{
					ListenerARN: ls.ListenerARN(),
					Actions:     []Action{forwardAction(core.LiteralStringToken("arn:external-1"), core.LiteralStringToken("arn:external-2"))},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 1, Rules: 2, UniqueTargetGroups: 3},
		},
		{
			name: "resources of another load balancer in the stack are not counted",
			build: func(stack core.Stack) *LoadBalancer {
				lb := NewLoadBalancer(stack, "LoadBalancer", LoadBalancerSpec{})
				tg := NewTargetGroup(stack, "tg-1", TargetGroupSpec{})
				ls := NewListener(stack, "80", ListenerSpec{LoadBalancerARN: lb.LoadBalancerARN()})
				NewListenerRule(stack, "80:1", ListenerRuleSpec{
					ListenerARN: ls.ListenerARN(),
					Actions:     []Action{forwardAction(tg.TargetGroupARN())},
				})

				frontendNLB := NewLoadBalancer(stack, "FrontendNlb", LoadBalancerSpec{})
				frontendTG := NewTargetGroup(stack, "FrontendNlb-tg-80", TargetGroupSpec{})
				frontendLS := NewListener(stack, "FrontendNlb-80", ListenerSpec{
					LoadBalancerARN: frontendNLB.LoadBalancerARN(),
					DefaultActions:  []Action{forwardAction(frontendTG.TargetGroupARN())},
				})
				NewListenerRule(stack, "FrontendNlb-80:1", ListenerRuleSpec{
					ListenerARN: frontendLS.ListenerARN(),
					Actions:     []Action{forwardAction(frontendTG.TargetGroupARN())},
				})
				return lb
			},
			want: LoadBalancerResourceCounts{Listeners: 1, Rules: 1, UniqueTargetGroups: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stack := core.NewDefaultStack(core.StackID{Namespace: "namespace", Name: "name"})
			lb := tt.build(stack)

			got, err := CountLoadBalancerResources(context.Background(), stack, lb)

			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLoadBalancerResourceCounts_ByResource(t *testing.T) {
	counts := LoadBalancerResourceCounts{Listeners: 2, Rules: 20, UniqueTargetGroups: 100}

	assert.Equal(t, map[string]int{
		"listeners":            2,
		"rules":                20,
		"unique_target_groups": 100,
	}, counts.ByResource())
}
