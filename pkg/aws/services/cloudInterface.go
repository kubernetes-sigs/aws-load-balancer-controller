package services

import "context"

type Cloud interface {
	// EC2 provides API to AWS EC2
	EC2() EC2

	// ELBV2 provides API to AWS ELBV2
	ELBV2() ELBV2

	// ACM provides API to AWS ACM
	ACM() ACM

	// Route53 provices API to AWS Route53
	Route53() Route53

	// WAFv2 provides API to AWS WAFv2
	WAFv2() WAFv2

	// WAFRegional provides API to AWS WAFRegional
	WAFRegional() WAFRegional

	// Shield provides API to AWS Shield
	Shield() Shield

	// RGT provides API to AWS RGT
	RGT() RGT

	// GlobalAccelerator provides API to AWS GlobalAccelerator
	GlobalAccelerator() GlobalAccelerator

	// Region for the kubernetes cluster
	Region() string

	// VpcID for the LoadBalancer resources.
	VpcID() string

	GetAssumedRoleELBV2(ctx context.Context, assumeRoleArn string, externalId string) (ELBV2, error)

	GetAssumedRoleEC2(ctx context.Context, assumeRoleArn string, externalId string) (EC2, error)

	// GetAssumedRoleRoute53 returns a Route53 client for the given role, or the default Route53 client if assumeRoleArn is empty
	GetAssumedRoleRoute53(ctx context.Context, assumeRoleArn string, externalId string) (Route53, error)
}
