package aws

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	smithymiddleware "github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/throttle"
	awsmetrics "sigs.k8s.io/aws-load-balancer-controller/v3/pkg/metrics/aws"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/version"
)

const (
	userAgent              = "elbv2.k8s.aws"
	apiTimeoutMiddlewareID = "APITimeout"
)

func NewAWSConfigGenerator(cfg CloudConfig, ec2IMDSEndpointMode imds.EndpointModeState, metricsCollector *awsmetrics.Collector) AWSConfigGenerator {
	return &awsConfigGeneratorImpl{
		cfg:                 cfg,
		ec2IMDSEndpointMode: ec2IMDSEndpointMode,
		metricsCollector:    metricsCollector,
	}

}

// AWSConfigGenerator is responsible for generating an aws config based on the running environment
type AWSConfigGenerator interface {
	GenerateAWSConfig(optFns ...func(*config.LoadOptions) error) (aws.Config, error)
}

type awsConfigGeneratorImpl struct {
	cfg                 CloudConfig
	ec2IMDSEndpointMode imds.EndpointModeState
	metricsCollector    *awsmetrics.Collector
}

func (gen *awsConfigGeneratorImpl) GenerateAWSConfig(optFns ...func(*config.LoadOptions) error) (aws.Config, error) {
	apiOptions := []func(stack *smithymiddleware.Stack) error{
		overrideUserAgentMiddleware(userAgent + "/" + version.GitVersion),
	}
	if gen.cfg.APITimeout > 0 {
		apiOptions = append(apiOptions, apiTimeoutMiddleware(gen.cfg.APITimeout))
	}

	defaultOpts := []func(*config.LoadOptions) error{
		config.WithRegion(gen.cfg.Region),
		config.WithRetryer(func() aws.Retryer {
			return retry.NewStandard(func(o *retry.StandardOptions) {
				o.RateLimiter = ratelimit.None
				o.MaxAttempts = gen.cfg.MaxRetries
			})
		}),
		config.WithEC2IMDSEndpointMode(gen.ec2IMDSEndpointMode),
		config.WithAPIOptions(apiOptions),
	}

	defaultOpts = append(defaultOpts, optFns...)

	awsConfig, err := config.LoadDefaultConfig(context.TODO(),
		defaultOpts...,
	)

	if err != nil {
		return aws.Config{}, err
	}

	if gen.cfg.ThrottleConfig != nil {
		throttler := throttle.NewThrottler(gen.cfg.ThrottleConfig)
		awsConfig.APIOptions = append(awsConfig.APIOptions, func(stack *smithymiddleware.Stack) error {
			return throttle.WithSDKRequestThrottleMiddleware(throttler)(stack)
		})
	}

	if gen.metricsCollector != nil {
		awsConfig.APIOptions = awsmetrics.WithSDKMetricCollector(gen.metricsCollector, awsConfig.APIOptions)
	}

	return awsConfig, nil
}

var _ AWSConfigGenerator = &awsConfigGeneratorImpl{}

// apiTimeoutMiddleware returns a middleware that bounds each AWS API operation, including all
// retry attempts and the backoff between them, by the given timeout. It runs right before the
// SDK retry middleware, so time spent waiting for the client-side throttle is not counted.
// Options passed to config.LoadDefaultConfig also reach the clients the credential providers
// build, so credential refreshes are bounded as well.
func apiTimeoutMiddleware(timeout time.Duration) func(stack *smithymiddleware.Stack) error {
	return func(stack *smithymiddleware.Stack) error {
		m := smithymiddleware.FinalizeMiddlewareFunc(apiTimeoutMiddlewareID, func(
			ctx context.Context, in smithymiddleware.FinalizeInput, next smithymiddleware.FinalizeHandler,
		) (smithymiddleware.FinalizeOutput, smithymiddleware.Metadata, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return next.HandleFinalize(ctx, in)
		})
		retryID := (&retry.Attempt{}).ID()
		if _, ok := stack.Finalize.Get(retryID); ok {
			return stack.Finalize.Insert(m, retryID, smithymiddleware.Before)
		}
		return stack.Finalize.Add(m, smithymiddleware.Before)
	}
}

// overrideUserAgentMiddleware returns a middleware that replaces the User-Agent
// header with the given value, stripping all SDK-generated metadata.
func overrideUserAgentMiddleware(ua string) func(stack *smithymiddleware.Stack) error {
	return func(stack *smithymiddleware.Stack) error {
		return stack.Build.Add(smithymiddleware.BuildMiddlewareFunc("OverrideUserAgent",
			func(ctx context.Context, in smithymiddleware.BuildInput, next smithymiddleware.BuildHandler) (smithymiddleware.BuildOutput, smithymiddleware.Metadata, error) {
				if req, ok := in.Request.(*smithyhttp.Request); ok {
					req.Header.Set("User-Agent", ua)
				}
				return next.HandleBuild(ctx, in)
			}), smithymiddleware.After)
	}
}
