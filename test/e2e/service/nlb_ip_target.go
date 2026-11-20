package service

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework"
	"sigs.k8s.io/aws-load-balancer-controller/v3/test/framework/utils"
)

type NLBIPTestStack struct {
	resourceStack *ResourceStack
}

func (s *NLBIPTestStack) Deploy(ctx context.Context, f *framework.Framework, svc *corev1.Service, dp *appsv1.Deployment, lbTypeSvcs []*corev1.Service, nonLbTypeSvcs []*corev1.Service, namespaceLabels map[string]string) error {
	s.resourceStack = NewResourceStack(dp, svc, lbTypeSvcs, nonLbTypeSvcs, "service-ip-e2e", namespaceLabels)
	return s.resourceStack.Deploy(ctx, f)
}

func (s *NLBIPTestStack) UpdateServiceAnnotations(ctx context.Context, f *framework.Framework, svcAnnotations map[string]string) error {
	return s.resourceStack.UpdateServiceAnnotations(ctx, f, svcAnnotations)
}

func (s *NLBIPTestStack) ScaleDeployment(ctx context.Context, f *framework.Framework, numReplicas int32) error {
	return s.resourceStack.ScaleDeployment(ctx, f, numReplicas)
}

func (s *NLBIPTestStack) Cleanup(ctx context.Context, f *framework.Framework) error {
	// Some tests are skipped if certain resources aren't passed in. Check that stack
	// exists before deletion to avoid nil pointer dereference
	if s.resourceStack == nil {
		return nil
	}

	return s.resourceStack.Cleanup(ctx, f)
}

func (s *NLBIPTestStack) GetLoadBalancerIngressHostName() string {
	return s.resourceStack.GetLoadBalancerIngressHostname()
}

// GetNamespace returns the generated namespace the stack was deployed into, for specs that need
// to read the Kubernetes objects the controller created alongside the AWS resources.
func (s *NLBIPTestStack) GetNamespace() string {
	return s.resourceStack.GetNamespace()
}

func (s *NLBIPTestStack) SendTrafficToLB(ctx context.Context, f *framework.Framework) error {
	httpClient := http.Client{Timeout: utils.PollIntervalMedium}
	protocol := "http"
	if s.listenerTLS() {
		protocol = "https"
		httpClient.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		}
	}
	// Choose the first port for now, TODO: verify all listeners
	port := s.resourceStack.svc.Spec.Ports[0].Port
	noerr := false
	for i := 0; i < 10; i++ {
		resp, err := httpClient.Get(fmt.Sprintf("%s://%s:%v/from-tls-client", protocol, s.GetLoadBalancerIngressHostName(), port))
		if err != nil {
			time.Sleep(2 * utils.PollIntervalLong)
			continue
		}
		noerr = true
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("Unexpected HTTP status code %v", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusOK {
			break
		}
	}
	if noerr {
		return nil
	}
	return fmt.Errorf("Unsuccessful after 10 retries")
}

func (s *NLBIPTestStack) listenerTLS() bool {
	_, ok := s.resourceStack.svc.Annotations["service.beta.kubernetes.io/aws-load-balancer-ssl-cert"]
	return ok
}

func (s *NLBIPTestStack) targetGroupTLS() bool {
	return false
}
