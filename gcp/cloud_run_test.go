package gcp_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/outblocks/cli-plugin-gcp/gcp"
	"github.com/outblocks/cli-plugin-gcp/internal/config"
	"github.com/outblocks/outblocks-plugin-go/env"
	"github.com/outblocks/outblocks-plugin-go/registry"
	"github.com/outblocks/outblocks-plugin-go/registry/fields"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/run/v1"
)

const ingressAnnotation = "run.googleapis.com/ingress"

// fakeCloudRun is a Cloud Run API that keeps a single service in memory.
type fakeCloudRun struct {
	svc *run.Service
}

func (f *fakeCloudRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var ret any = f.svc

	switch {
	case strings.HasSuffix(r.URL.Path, ":getIamPolicy"):
		ret = &run.Policy{}
	case r.Method == http.MethodPost, r.Method == http.MethodPut:
		svc := &run.Service{}

		err := json.NewDecoder(r.Body).Decode(svc)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		svc.Status = &run.ServiceStatus{}
		f.svc = svc
		ret = svc
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ret)
}

// newFakeCloudRun routes all Google API clients created during the test to a fake Cloud Run API.
func newFakeCloudRun(t *testing.T) (*fakeCloudRun, *config.PluginContext) {
	t.Helper()

	fake := &fakeCloudRun{}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)

	defaultTransport := http.DefaultTransport

	t.Cleanup(func() { http.DefaultTransport = defaultTransport })

	http.DefaultTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
	}

	cred := &google.Credentials{TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"})}

	return fake, config.NewPluginContext(env.NewEnv(), cred, &config.Settings{})
}

// newCloudRun sets egress and probes as they always differ from the real state when missing.
func newCloudRun(ingress fields.StringInputField) *gcp.CloudRun {
	return &gcp.CloudRun{
		Name:          fields.String("app"),
		ProjectID:     fields.String("project"),
		Region:        fields.String("region"),
		Image:         fields.String("image"),
		Ingress:       ingress,
		EgressNetwork: fields.String("network"),
		EgressSubnet:  fields.String("subnet"),

		LivenessProbeHTTPPath: fields.String("/"),
		StartupProbeHTTPPath:  fields.String("/"),
	}
}

// diffCloudRun registers an already deployed service, reads its real state and returns changed fields.
func diffCloudRun(t *testing.T, pctx *config.PluginContext, o *gcp.CloudRun) []string {
	t.Helper()

	reg := registry.NewRegistry(&registry.Options{Read: true})

	_, err := reg.RegisterPluginResource("test", "app", o)
	if err != nil {
		t.Fatalf("RegisterPluginResource() = %q, expected non error", err)
	}

	diff, err := reg.ProcessAndDiff(t.Context(), pctx)
	if err != nil {
		t.Fatalf("ProcessAndDiff() = %q, expected non error", err)
	}

	if len(diff) == 0 {
		return nil
	}

	if diff[0].Type != registry.DiffTypeUpdate {
		t.Fatalf("diff type = %d, expected update", diff[0].Type)
	}

	return diff[0].Fields
}

func TestCloudRunIngress(t *testing.T) {
	tests := []struct {
		name     string
		ingress  func() fields.StringInputField
		expected string
		drifted  string
	}{
		{
			name:     "not set",
			ingress:  func() fields.StringInputField { return nil },
			expected: "all",
			drifted:  "internal",
		},
		{
			name:     "internal",
			ingress:  func() fields.StringInputField { return fields.String("internal") },
			expected: "internal",
			drifted:  "all",
		},
		{
			name:     "internal-and-cloud-load-balancing",
			ingress:  func() fields.StringInputField { return fields.String("internal-and-cloud-load-balancing") },
			expected: "internal-and-cloud-load-balancing",
			drifted:  "all",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake, pctx := newFakeCloudRun(t)

			// With canceled context, create and update send the service but do not wait for it to be ready.
			canceledCtx, cancel := context.WithCancel(t.Context())
			cancel()

			o := newCloudRun(test.ingress())

			_, err := registry.NewRegistry(&registry.Options{}).RegisterPluginResource("test", "app", o)
			if err != nil {
				t.Fatalf("RegisterPluginResource() = %q, expected non error", err)
			}

			err = o.Create(canceledCtx, pctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Create() = %v, expected: %v", err, context.Canceled)
			}

			if got := fake.svc.Metadata.Annotations[ingressAnnotation]; got != test.expected {
				t.Fatalf("ingress after create = %q, expected: %q", got, test.expected)
			}

			if changed := diffCloudRun(t, pctx, newCloudRun(test.ingress())); len(changed) != 0 {
				t.Fatalf("changed fields after create = %q, expected none", changed)
			}

			// Change ingress outside of the plugin.
			fake.svc.Metadata.Annotations[ingressAnnotation] = test.drifted

			o = newCloudRun(test.ingress())

			if changed := diffCloudRun(t, pctx, o); !slices.Equal(changed, []string{"Ingress"}) {
				t.Fatalf("changed fields after drift = %q, expected only Ingress", changed)
			}

			err = o.Update(canceledCtx, pctx)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Update() = %v, expected: %v", err, context.Canceled)
			}

			if got := fake.svc.Metadata.Annotations[ingressAnnotation]; got != test.expected {
				t.Fatalf("ingress after update = %q, expected: %q", got, test.expected)
			}
		})
	}
}
