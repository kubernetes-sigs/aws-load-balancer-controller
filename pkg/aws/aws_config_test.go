package aws

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
	smithymiddleware "github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/aws/throttle"
	"sigs.k8s.io/aws-load-balancer-controller/v3/pkg/version"
)

// staticEC2EndpointResolver redirects all ec2 calls to a fixed URL.
type staticEC2EndpointResolver struct{ url string }

func (r staticEC2EndpointResolver) ResolveEndpoint(_ context.Context, _ ec2.EndpointParameters) (smithyendpoints.Endpoint, error) {
	u, err := url.Parse(r.url)
	if err != nil {
		return smithyendpoints.Endpoint{}, err
	}
	return smithyendpoints.Endpoint{URI: *u}, nil
}

func TestGenerateAWSConfig_UserAgentHeader(t *testing.T) {
	tests := []struct {
		name       string
		gitVersion string
		wantUA     string
	}{
		{
			name:       "user agent is exactly elbv2.k8s.aws/<version>",
			gitVersion: "v2.14.1",
			wantUA:     "elbv2.k8s.aws/v2.14.1",
		},
		{
			name:       "user agent reflects updated git version",
			gitVersion: "v3.0.0",
			wantUA:     "elbv2.k8s.aws/v3.0.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			version.GitVersion = tt.gitVersion

			var capturedUA string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedUA = r.Header.Get("User-Agent")
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()

			gen := NewAWSConfigGenerator(CloudConfig{Region: "us-east-1", MaxRetries: 1}, imds.EndpointModeStateIPv4, nil)
			awsCfg, err := gen.GenerateAWSConfig(
				config.WithCredentialsProvider(aws.AnonymousCredentials{}),
			)
			require.NoError(t, err)

			ec2Client := ec2.NewFromConfig(awsCfg, func(o *ec2.Options) {
				o.EndpointResolverV2 = staticEC2EndpointResolver{url: srv.URL}
			})
			_, _ = ec2Client.DescribeInstances(t.Context(), &ec2.DescribeInstancesInput{})

			require.NotEmpty(t, capturedUA, "no request was captured")
			assert.Equal(t, tt.wantUA, capturedUA)
		})
	}
}

// stalledServer accepts requests and never answers them. It records how many requests it got
// and when each of them was abandoned by the client.
type stalledServer struct {
	*httptest.Server
	release   chan struct{}
	requests  atomic.Int32
	abandoned chan time.Time
}

func newStalledServer(t *testing.T) *stalledServer {
	s := &stalledServer{release: make(chan struct{}), abandoned: make(chan time.Time, 100)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		// The server notices that the client went away only after the body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			s.abandoned <- time.Now()
		case <-s.release:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(func() {
		close(s.release)
		s.Close()
	})
	return s
}

// noSharedConfig keeps the developer's ~/.aws files out of the tests.
var noSharedConfig = []func(*config.LoadOptions) error{
	config.WithSharedConfigFiles([]string{}),
	config.WithSharedCredentialsFiles([]string{}),
}

func TestGenerateAWSConfig_APITimeoutBoundsStalledCall(t *testing.T) {
	const apiTimeout = 200 * time.Millisecond
	srv := newStalledServer(t)

	gen := NewAWSConfigGenerator(CloudConfig{Region: "us-east-1", MaxRetries: 10, APITimeout: apiTimeout}, imds.EndpointModeStateIPv4, nil)
	awsCfg, err := gen.GenerateAWSConfig(append(noSharedConfig, config.WithCredentialsProvider(aws.AnonymousCredentials{}))...)
	require.NoError(t, err)
	ec2Client := ec2.NewFromConfig(awsCfg, func(o *ec2.Options) {
		o.EndpointResolverV2 = staticEC2EndpointResolver{url: srv.URL}
	})

	// Without the API timeout the call would hang; fail the test instead.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := time.Now()
	_, err = ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, elapsed, apiTimeout)
	// The SDK retries attempts that hit an http.Client timeout, so a per-attempt client
	// timeout would take 10 x 200ms plus the backoff between attempts here.
	assert.Less(t, elapsed, 5*apiTimeout)
	assert.EqualValues(t, 1, srv.requests.Load())
}

func TestGenerateAWSConfig_APITimeoutDeadline(t *testing.T) {
	tests := []struct {
		name           string
		apiTimeout     time.Duration
		parentTimeout  time.Duration
		wantDeadline   bool
		wantDeadlineIn time.Duration
	}{
		{
			name:       "zero disables the timeout",
			apiTimeout: 0,
		},
		{
			name:           "timeout sets the deadline",
			apiTimeout:     time.Minute,
			wantDeadline:   true,
			wantDeadlineIn: time.Minute,
		},
		{
			name:           "earlier caller deadline is kept",
			apiTimeout:     time.Minute,
			parentTimeout:  10 * time.Second,
			wantDeadline:   true,
			wantDeadlineIn: 10 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errStop := errors.New("stop")
			var gotDeadline time.Time
			var gotOK bool
			var finalize []string
			probe := func(stack *smithymiddleware.Stack) error {
				return stack.Finalize.Insert(smithymiddleware.FinalizeMiddlewareFunc("probe", func(
					ctx context.Context, in smithymiddleware.FinalizeInput, next smithymiddleware.FinalizeHandler,
				) (smithymiddleware.FinalizeOutput, smithymiddleware.Metadata, error) {
					gotDeadline, gotOK = ctx.Deadline()
					finalize = stack.Finalize.List()
					return smithymiddleware.FinalizeOutput{}, smithymiddleware.Metadata{}, errStop
				}), "Retry", smithymiddleware.After)
			}

			cloudCfg := CloudConfig{
				Region:         "us-east-1",
				MaxRetries:     10,
				APITimeout:     tt.apiTimeout,
				ThrottleConfig: throttle.NewDefaultServiceOperationsThrottleConfig(),
			}
			gen := NewAWSConfigGenerator(cloudCfg, imds.EndpointModeStateIPv4, nil)
			awsCfg, err := gen.GenerateAWSConfig(append(noSharedConfig, config.WithCredentialsProvider(aws.AnonymousCredentials{}))...)
			require.NoError(t, err)
			ec2Client := ec2.NewFromConfig(awsCfg, func(o *ec2.Options) {
				o.APIOptions = append(o.APIOptions, probe)
			})

			ctx := t.Context()
			if tt.parentTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.parentTimeout)
				defer cancel()
			}
			start := time.Now()
			_, err = ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
			require.ErrorIs(t, err, errStop)

			assert.Equal(t, tt.wantDeadline, gotOK)
			if tt.wantDeadline {
				assert.WithinDuration(t, start.Add(tt.wantDeadlineIn), gotDeadline, time.Second)
			}
			if tt.apiTimeout > 0 {
				// The deadline wraps the retry loop, but not the client-side throttle.
				assert.Less(t, slices.Index(finalize, "requestThrottle"), slices.Index(finalize, apiTimeoutMiddlewareID))
				assert.Equal(t, slices.Index(finalize, apiTimeoutMiddlewareID)+1, slices.Index(finalize, "Retry"))
			} else {
				assert.NotContains(t, finalize, apiTimeoutMiddlewareID)
			}
		})
	}
}

func TestGenerateAWSConfig_APITimeoutBoundsCredentialRefresh(t *testing.T) {
	const apiTimeout = 200 * time.Millisecond

	tests := []struct {
		name  string
		setup func(t *testing.T, credsURL string)
	}{
		{
			name: "web identity (IRSA)",
			setup: func(t *testing.T, credsURL string) {
				tokenFile := filepath.Join(t.TempDir(), "token")
				require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))
				t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
				t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/test")
				t.Setenv("AWS_ENDPOINT_URL_STS", credsURL)
			},
		},
		{
			name: "container credentials (EKS Pod Identity)",
			setup: func(t *testing.T, credsURL string) {
				t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", credsURL+"/creds")
				t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN", "token")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, env := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
				"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
				"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_EC2_METADATA_DISABLED"} {
				t.Setenv(env, "")
			}
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			credsSrv := newStalledServer(t)
			tt.setup(t, credsSrv.URL)
			apiSrv := newStalledServer(t)

			gen := NewAWSConfigGenerator(CloudConfig{Region: "us-east-1", MaxRetries: 10, APITimeout: apiTimeout}, imds.EndpointModeStateIPv4, nil)
			awsCfg, err := gen.GenerateAWSConfig(noSharedConfig...)
			require.NoError(t, err)
			ec2Client := ec2.NewFromConfig(awsCfg, func(o *ec2.Options) {
				o.EndpointResolverV2 = staticEC2EndpointResolver{url: apiSrv.URL}
			})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			start := time.Now()
			_, err = ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{})
			require.Error(t, err)

			// The SDK refreshes credentials detached from the caller's context, so only the
			// timeout on the credential client itself stops the stalled request.
			select {
			case at := <-credsSrv.abandoned:
				assert.Less(t, at.Sub(start), 5*apiTimeout)
			case <-time.After(5 * time.Second):
				t.Fatal("stalled credential request was not cancelled")
			}
			assert.EqualValues(t, 0, apiSrv.requests.Load())
		})
	}
}
