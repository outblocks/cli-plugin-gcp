package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/creasty/defaults"
	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/outblocks/cli-plugin-gcp/gcp"
	"github.com/outblocks/cli-plugin-gcp/internal/config"
	apiv1 "github.com/outblocks/outblocks-plugin-go/gen/api/v1"
	"github.com/outblocks/outblocks-plugin-go/registry"
	"github.com/outblocks/outblocks-plugin-go/registry/fields"
	"github.com/outblocks/outblocks-plugin-go/types"
	plugin_util "github.com/outblocks/outblocks-plugin-go/util"
	"github.com/outblocks/outblocks-plugin-go/util/command"
)

type CloudRunSettings struct {
	Region      string `json:"region"`
	ProjectHash string `json:"project_hash"`
	RegionCode  string `json:"region_code"`
}

func (s *CloudRunSettings) URLSuffix() string {
	if s == nil {
		return "undefined-undefined"
	}

	return fmt.Sprintf("%s-%s", s.ProjectHash, s.RegionCode)
}

type ServiceApp struct {
	Image              *gcp.Image
	CloudRun           *gcp.CloudRun
	CloudSchedulerJobs []*gcp.CloudSchedulerJob

	App        *apiv1.App
	Skip       bool
	Destroy    bool
	Build      *apiv1.AppBuild
	Props      *types.ServiceAppProperties
	DeployOpts *ServiceAppDeployOptions
}

type ServiceAppArgs struct {
	ProjectID string
	Region    string
	Env       map[string]string
	Vars      map[string]any
	Databases []*DatabaseDep
	Settings  *CloudRunSettings
}

type ServiceAppDeployOptions struct {
	types.ServiceAppDeployOptions

	SkipRunsd bool `json:"skip_runsd" default:"true"`

	ContainerConcurrency int    `json:"container_concurrency" default:"250"`
	ExecutionEnvironment string `json:"execution_environment" default:"gen1"`
	CPUThrottling        *bool  `json:"cpu_throttling" default:"true"`
	StartupCPUBoost      *bool  `json:"startup_cpu_boost" default:"false"`
	Ingress              string `json:"ingress"` // options: all, internal, internal-and-cloud-load-balancing
	ServiceAccountName   string `json:"service_account_name"`
	EgressNetwork        string `json:"egress_network"`
	EgressSubnet         string `json:"egress_subnet"`
	EgressMode           string `json:"egress_mode" default:"private-ranges-only"`
}

func NewServiceAppDeployOptions(in map[string]any) (*ServiceAppDeployOptions, error) {
	o := &ServiceAppDeployOptions{}

	err := plugin_util.MapstructureJSONDecode(in, o)
	if err != nil {
		return nil, fmt.Errorf("error decoding service app deploy options: %w", err)
	}

	err = defaults.Set(o)
	if err != nil {
		return nil, err
	}

	// Manual defaults.
	if o.CPULimit == 0 {
		o.CPULimit = 1
	}

	if o.MemoryLimit == 0 {
		o.MemoryLimit = 256
	}

	if o.MaxScale == 0 {
		o.MaxScale = 100
	}

	if o.Timeout == 0 {
		o.Timeout = 300
	}

	if o.MinScale > o.MaxScale {
		o.MinScale = o.MaxScale
	}

	// Default only when not set at all, an empty value should not silently allow all traffic.
	if _, ok := in["ingress"]; !ok && o.Ingress == "" {
		o.Ingress = "all"
	}

	ingressError := "must be one of: all, internal, internal-and-cloud-load-balancing"

	return o, validation.ValidateStruct(o,
		validation.Field(&o.CPULimit, validation.In(1.0, 2.0, 4.0, 6.0, 8.0)),
		validation.Field(&o.MemoryLimit, validation.Min(128), validation.Max(32768)),
		validation.Field(&o.MinScale, validation.Min(0), validation.Max(20_000)),
		validation.Field(&o.MaxScale, validation.Min(1), validation.Max(20_000)),
		validation.Field(&o.Timeout, validation.Min(1), validation.Max(3600)),
		validation.Field(&o.ContainerConcurrency, validation.Min(1), validation.Max(1000)),
		validation.Field(&o.Ingress,
			validation.Required.Error(ingressError),
			validation.In("all", "internal", "internal-and-cloud-load-balancing").Error(ingressError),
		),
	)
}

func NewServiceApp(plan *apiv1.AppPlan, destroy bool) (*ServiceApp, error) {
	opts, err := types.NewServiceAppProperties(plan.State.App.Properties.AsMap())
	if err != nil {
		return nil, err
	}

	deployOpts, err := NewServiceAppDeployOptions(plan.State.App.Properties.AsMap())
	if err != nil {
		return nil, err
	}

	if plan.Build == nil {
		plan.Build = &apiv1.AppBuild{}
	}

	return &ServiceApp{
		App:        plan.State.App,
		Skip:       plan.Skip,
		Destroy:    destroy,
		Build:      plan.Build,
		Props:      opts,
		DeployOpts: deployOpts,
	}, nil
}

func (o *ServiceApp) ID(pctx *config.PluginContext) string {
	return gcp.ID(pctx.Env(), o.App.Id)
}

func (o *ServiceApp) addRunsd(ctx context.Context, pctx *config.PluginContext, apply bool) error {
	dockerCli, err := pctx.DockerClient()
	if err != nil {
		return err
	}

	runsdImage := strings.SplitN(o.Build.LocalDockerImage, ":", 2)[0] + "/runsd"

	var runsdImageSHA string

	if !apply {
		inspect, err := dockerCli.ImageInspect(ctx, o.Build.LocalDockerImage)
		if err != nil {
			return err
		}

		dir, err := os.MkdirTemp("", "runsd")
		if err != nil {
			return err
		}

		defer os.RemoveAll(dir)

		entrypoint := []string{"/bin/runsd"}
		homeEnv := ""

		if inspect.Config.User != "" {
			homeEnv = fmt.Sprintf("ENV HOME=/home/%s", inspect.Config.User)
			entrypoint = append(entrypoint, "--user", inspect.Config.User)
		}

		entrypoint = append(entrypoint, "--")

		var dockerSuffix string

		if len(inspect.Config.Entrypoint) != 0 {
			entrypoint = append(entrypoint, inspect.Config.Entrypoint...)

			if len(inspect.Config.Cmd) > 0 {
				dockerSuffix = fmt.Sprintf(`CMD ["%s"]`, strings.Join(inspect.Config.Cmd, `" , "`)) //nolint:gocritic
			}
		} else {
			entrypoint = append(entrypoint, inspect.Config.Cmd...)
		}

		dockerfileContent := fmt.Sprintf(`
FROM %s
USER root
%s

ADD %s /bin/runsd
RUN chmod +x /bin/runsd

ENTRYPOINT ["%s"]
%s`,
			o.Build.LocalDockerImage,
			homeEnv,
			gcp.RunsdDownloadLink,
			strings.Join(entrypoint, `", "`),
			dockerSuffix,
		)

		dockerfile := filepath.Join(dir, "Dockerfile")

		err = os.WriteFile(dockerfile, []byte(dockerfileContent), 0o600)
		if err != nil {
			return err
		}

		cmd, err := command.New(
			exec.Command("docker", "build", "--platform=linux/amd64", "--tag", runsdImage, "."), //nolint:noctx
			command.WithDir(dir),
			command.WithEnv([]string{"DOCKER_BUILDKIT=1"}),
		)
		if err != nil {
			return err
		}

		done := make(chan struct{})

		var stderr []byte

		go func() {
			_, _ = io.ReadAll(cmd.Stdout())
		}()

		go func() {
			stderr, _ = io.ReadAll(cmd.Stderr())

			close(done)
		}()

		err = cmd.Run()
		if err != nil {
			return err
		}

		err = cmd.Wait()
		if err != nil {
			<-done

			if len(stderr) != 0 {
				return errors.New(string(stderr))
			}

			return err
		}
	}

	inspect, err := dockerCli.ImageInspect(ctx, runsdImage)
	if err != nil {
		return err
	}

	runsdImageSHA = inspect.ID

	o.Image.SourceHash = fields.String(runsdImageSHA)
	o.Image.Source = fields.String(runsdImage)

	return nil
}

func (o *ServiceApp) Plan(ctx context.Context, pctx *config.PluginContext, r *registry.Registry, c *ServiceAppArgs, apply bool) error {
	// Add GCR docker image.
	o.Image = &gcp.Image{
		Name:      fields.String(gcp.ImageID(pctx.Env(), o.App.Id)),
		ProjectID: fields.String(c.ProjectID),
		Region:    fields.String(c.Region),
		Pull:      false,
	}

	if o.Build.LocalDockerImage != "" && o.Build.LocalDockerHash != "" {
		if !o.DeployOpts.SkipRunsd {
			if o.Props.Container.Port == 80 {
				return fmt.Errorf("cannot inject runsd to service app '%s' running at port 80 - run at different port", o.App.Name)
			}

			err := o.addRunsd(ctx, pctx, apply)
			if err != nil {
				return fmt.Errorf("adding runsd to image of service app '%s' failed: %w", o.App.Name, err)
			}
		} else {
			o.Image.SourceHash = fields.String(o.Build.LocalDockerHash)
			o.Image.Source = fields.String(o.Build.LocalDockerImage)
		}
	}

	_, err := r.RegisterAppResource(o.App, "image", o.Image)
	if err != nil {
		return err
	}

	if !o.Image.IsExisting() && o.Build.LocalDockerHash == "" && !o.Skip && !o.Destroy {
		return fmt.Errorf("image for app '%s' is missing", o.App.Name)
	}

	// Expand env vars.
	cloudRunHash := "unknown"

	if c.Settings != nil {
		cloudRunHash = c.Settings.ProjectHash
	}

	if c.Env == nil {
		c.Env = make(map[string]string)
	}

	c.Env["CLOUD_RUN_PROJECT_HASH"] = cloudRunHash

	envVars := make(map[string]fields.Field, len(c.Env))
	eval := fields.NewFieldVarEvaluator(c.Vars)

	for k, v := range c.Env {
		exp, err := eval.Expand(v)
		if err != nil {
			return err
		}

		envVars[k] = exp
	}

	// Add cloud run service.
	cloudSQLconnFmt := make([]string, len(c.Databases))
	cloudSQLconnNames := make([]any, len(c.Databases))

	for i, db := range c.Databases {
		cloudSQLconnFmt[i] = "%s"
		cloudSQLconnNames[i] = db.CloudSQL.ConnectionName
	}

	cmd := make([]fields.Field, len(o.Props.Container.Entrypoint.ArrayOrShell()))
	for i, v := range o.Props.Container.Entrypoint.ArrayOrShell() {
		cmd[i] = fields.String(v)
	}

	args := make([]fields.Field, len(o.Props.Container.Command.ArrayOrShell()))
	for i, v := range o.Props.Container.Command.ArrayOrShell() {
		args[i] = fields.String(v)
	}

	o.CloudRun = &gcp.CloudRun{
		Name:      fields.String(o.ID(pctx)),
		ProjectID: fields.String(c.ProjectID),
		Region:    fields.String(c.Region),
		Command:   fields.Array(cmd),
		Args:      fields.Array(args),
		Image:     o.Image.ImageName(),
		IsPublic:  fields.Bool(!o.Props.Private),

		CloudSQLInstances:    fields.Sprintf(strings.Join(cloudSQLconnFmt, ","), cloudSQLconnNames...),
		MinScale:             fields.Int(o.DeployOpts.MinScale),
		MaxScale:             fields.Int(o.DeployOpts.MaxScale),
		CPULimit:             fields.String(fmt.Sprintf("%dm", int(o.DeployOpts.CPULimit*1000))),
		MemoryLimit:          fields.String(fmt.Sprintf("%dMi", o.DeployOpts.MemoryLimit)),
		ContainerConcurrency: fields.Int(o.DeployOpts.ContainerConcurrency),
		TimeoutSeconds:       fields.Int(o.DeployOpts.Timeout),
		Port:                 fields.Int(o.Props.Container.Port),
		EnvVars:              fields.Map(envVars),
		Ingress:              fields.String(o.DeployOpts.Ingress),
		ExecutionEnvironment: fields.String(o.DeployOpts.ExecutionEnvironment),
		CPUThrottling:        fields.Bool(*o.DeployOpts.CPUThrottling),
		StartupCPUBoost:      fields.Bool(*o.DeployOpts.StartupCPUBoost),
		ServiceAccountName:   fields.String(o.DeployOpts.ServiceAccountName),
		EgressNetwork:        fields.String(o.DeployOpts.EgressNetwork),
		EgressSubnet:         fields.String(o.DeployOpts.EgressSubnet),
		EgressMode:           fields.String(o.DeployOpts.EgressMode),

		LivenessProbeHTTPPath:            fields.String(o.Props.Container.LivenessProbe.HTTPPath),
		LivenessProbeGRPCService:         fields.String(o.Props.Container.LivenessProbe.GRPCService),
		LivenessProbePort:                fields.Int(o.Props.Container.LivenessProbe.Port),
		LivenessProbeInitialDelaySeconds: fields.Int(o.Props.Container.LivenessProbe.InitialDelaySeconds),
		LivenessProbePeriodSeconds:       fields.Int(o.Props.Container.LivenessProbe.PeriodSeconds),
		LivenessProbeTimeoutSeconds:      fields.Int(o.Props.Container.LivenessProbe.TimeoutSeconds),
		LivenessProbeFailureThreshold:    fields.Int(o.Props.Container.LivenessProbe.FailureThreshold),

		StartupProbeHTTPPath:            fields.String(o.Props.Container.StartupProbe.HTTPPath),
		StartupProbeGRPCService:         fields.String(o.Props.Container.StartupProbe.GRPCService),
		StartupProbePort:                fields.Int(o.Props.Container.StartupProbe.Port),
		StartupProbeInitialDelaySeconds: fields.Int(o.Props.Container.StartupProbe.InitialDelaySeconds),
		StartupProbePeriodSeconds:       fields.Int(o.Props.Container.StartupProbe.PeriodSeconds),
		StartupProbeTimeoutSeconds:      fields.Int(o.Props.Container.StartupProbe.TimeoutSeconds),
		StartupProbeFailureThreshold:    fields.Int(o.Props.Container.StartupProbe.FailureThreshold),
	}

	_, err = r.RegisterAppResource(o.App, "cloud_run", o.CloudRun)
	if err != nil {
		return err
	}

	if o.App.Url != "" {
		schedulers, err := addCloudSchedulers(pctx, r, o.App, c.ProjectID, c.Region, o.Props.Scheduler)
		if err != nil {
			return err
		}

		o.CloudSchedulerJobs = schedulers
	}

	return nil
}
