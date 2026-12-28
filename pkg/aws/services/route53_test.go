package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/cache"
)

func newCachedRoute53Client(zones []types.HostedZone) *route53Client {
	c := &route53Client{
		hostedZonesCache:    cache.NewExpiring(),
		hostedZonesCacheTTL: defaultHostedZonesCacheTTL,
	}
	c.hostedZonesCache.Set(hostedZonesCacheKey, zones, time.Hour)
	return c
}

func hostedZone(id, name string) types.HostedZone {
	return types.HostedZone{Id: awssdk.String(id), Name: awssdk.String(name)}
}

func privateHostedZone(id, name string) types.HostedZone {
	return types.HostedZone{
		Id:     awssdk.String(id),
		Name:   awssdk.String(name),
		Config: &types.HostedZoneConfig{PrivateZone: true},
	}
}

func TestGetHostedZoneID(t *testing.T) {
	tests := []struct {
		name   string
		domain string
		zones  []types.HostedZone
		want   string
	}{
		{
			name:   "exact apex match",
			domain: "example.com",
			zones:  []types.HostedZone{hostedZone("Z_EXAMPLE", "example.com.")},
			want:   "Z_EXAMPLE",
		},
		{
			name:   "wildcard SAN two labels below the zone",
			domain: "*.app.sub.example.com",
			zones:  []types.HostedZone{hostedZone("Z_SUB", "sub.example.com.")},
			want:   "Z_SUB",
		},
		{
			name:   "longest suffix wins over parent zone",
			domain: "*.app.sub.example.com",
			zones: []types.HostedZone{
				hostedZone("Z_PARENT", "example.com."),
				hostedZone("Z_SUB", "sub.example.com."),
			},
			want: "Z_SUB",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCachedRoute53Client(tt.zones)
			got, err := c.GetHostedZoneID(context.Background(), tt.domain)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, awssdk.ToString(got))
		})
	}
}

func TestGetPublicHostedZoneID(t *testing.T) {
	tests := []struct {
		name    string
		domain  string
		zones   []types.HostedZone
		want    string
		wantErr bool
	}{
		{
			name:   "split-horizon: public chosen even though private zone is more specific",
			domain: "app.sub.example.com",
			zones: []types.HostedZone{
				hostedZone("Z_PUBLIC", "example.com."),
				privateHostedZone("Z_PRIVATE", "sub.example.com."),
			},
			want: "Z_PUBLIC",
		},
		{
			name:   "only a private zone matches: fail fast",
			domain: "app.sub.example.com",
			zones: []types.HostedZone{
				privateHostedZone("Z_PRIVATE", "sub.example.com."),
			},
			wantErr: true,
		},
		{
			name:   "multiple public zones match: longest suffix wins",
			domain: "*.app.sub.example.com",
			zones: []types.HostedZone{
				hostedZone("Z_PARENT", "example.com."),
				hostedZone("Z_SUB", "sub.example.com."),
			},
			want: "Z_SUB",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newCachedRoute53Client(tt.zones)
			got, err := c.GetPublicHostedZoneID(context.Background(), tt.domain)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, awssdk.ToString(got))
		})
	}
}

// The unfiltered lookup (delete path) must still resolve private zones so legacy
// records written there can be cleaned up.
func TestGetHostedZoneID_UnfilteredReturnsPrivate(t *testing.T) {
	c := newCachedRoute53Client([]types.HostedZone{
		hostedZone("Z_PUBLIC", "example.com."),
		privateHostedZone("Z_PRIVATE", "sub.example.com."),
	})
	got, err := c.GetHostedZoneID(context.Background(), "app.sub.example.com")
	assert.NoError(t, err)
	assert.Equal(t, "Z_PRIVATE", awssdk.ToString(got))
}

// The route53 client is a concrete type, so the paging loop is tested against a local HTTP server.
func TestListHostedZones_CollectsAllPages(t *testing.T) {
	var calls int32
	var markers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		marker := r.URL.Query().Get("marker")
		markers = append(markers, marker)
		w.Header().Set("Content-Type", "text/xml")
		zone := func(id, name string) string {
			return fmt.Sprintf("<HostedZone><Id>/hostedzone/%s</Id><Name>%s</Name><CallerReference>r</CallerReference></HostedZone>", id, name)
		}
		if marker == "" {
			fmt.Fprintf(w, `<ListHostedZonesResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZones>%s</HostedZones><IsTruncated>true</IsTruncated><NextMarker>Z1</NextMarker><MaxItems>1</MaxItems></ListHostedZonesResponse>`, zone("Z1", "other.com."))
			return
		}
		fmt.Fprintf(w, `<ListHostedZonesResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZones>%s</HostedZones><IsTruncated>false</IsTruncated><MaxItems>1</MaxItems></ListHostedZonesResponse>`, zone("Z2", "example.com."))
	}))
	defer srv.Close()

	client := route53.New(route53.Options{
		Region:       "us-east-1",
		BaseEndpoint: awssdk.String(srv.URL),
		Credentials:  awssdk.AnonymousCredentials{},
	})
	c := &route53Client{
		staticClient:        client,
		hostedZonesCache:    cache.NewExpiring(),
		hostedZonesCacheTTL: defaultHostedZonesCacheTTL,
	}

	got, err := c.GetPublicHostedZoneID(context.Background(), "app.example.com")
	assert.NoError(t, err)
	assert.Equal(t, "/hostedzone/Z2", awssdk.ToString(got))
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls))
	assert.Equal(t, []string{"", "Z1"}, markers)

	cached, ok := c.hostedZonesCache.Get(hostedZonesCacheKey)
	assert.True(t, ok)
	assert.Len(t, cached.([]types.HostedZone), 2)

	// second lookup is served from the cache
	_, err = c.GetHostedZoneID(context.Background(), "app.example.com")
	assert.NoError(t, err)
	assert.Equal(t, int32(2), atomic.LoadInt32(&calls))
}
