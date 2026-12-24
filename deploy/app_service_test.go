package deploy_test

import (
	"strings"
	"testing"

	"github.com/outblocks/cli-plugin-gcp/deploy"
	"github.com/outblocks/cli-plugin-gcp/internal/config"
	"github.com/outblocks/outblocks-plugin-go/env"
	apiv1 "github.com/outblocks/outblocks-plugin-go/gen/api/v1"
	"github.com/outblocks/outblocks-plugin-go/registry"
	"google.golang.org/protobuf/types/known/structpb"
)

func newServiceApp(t *testing.T, properties map[string]any) (*deploy.ServiceApp, error) {
	t.Helper()

	props, err := structpb.NewStruct(properties)
	if err != nil {
		t.Fatalf("NewStruct() = %q, expected non error", err)
	}

	return deploy.NewServiceApp(&apiv1.AppPlan{
		State: &apiv1.AppState{App: &apiv1.App{Id: "app", Name: "app", Properties: props}},
		Skip:  true, // Image is not built in tests.
	}, false)
}

func TestServiceAppIngress(t *testing.T) {
	tests := []struct {
		name       string
		properties map[string]any
		expected   string
	}{
		{name: "not set", properties: map[string]any{}, expected: "all"},
		{name: "all", properties: map[string]any{"ingress": "all"}, expected: "all"},
		{name: "internal", properties: map[string]any{"ingress": "internal"}, expected: "internal"},
		{
			name:       "internal-and-cloud-load-balancing",
			properties: map[string]any{"ingress": "internal-and-cloud-load-balancing"},
			expected:   "internal-and-cloud-load-balancing",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app, err := newServiceApp(t, test.properties)
			if err != nil {
				t.Fatalf("NewServiceApp(%v) = %q, expected non error", test.properties, err)
			}

			pctx := config.NewPluginContext(env.NewEnv(), nil, &config.Settings{})
			reg := registry.NewRegistry(&registry.Options{})

			err = app.Plan(t.Context(), pctx, reg, &deploy.ServiceAppArgs{ProjectID: "project", Region: "region"}, false)
			if err != nil {
				t.Fatalf("Plan() = %q, expected non error", err)
			}

			if got := app.CloudRun.Ingress.Wanted(); got != test.expected {
				t.Fatalf("Cloud Run ingress = %q, expected: %q", got, test.expected)
			}
		})
	}
}

func TestServiceAppInvalidIngress(t *testing.T) {
	expected := "ingress: must be one of: all, internal, internal-and-cloud-load-balancing"

	for _, ingress := range []any{"none", "ALL", "internal-and-gclb", "", nil} {
		_, err := newServiceApp(t, map[string]any{"ingress": ingress})
		if err == nil || !strings.Contains(err.Error(), expected) {
			t.Fatalf("NewServiceApp() with ingress %v = %v, expected error: %q", ingress, err, expected)
		}
	}
}
