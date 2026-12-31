package config

import (
	"flag"
	"os"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/zebrunner/esg/utils"
)

const (
	// public zebrunner ECR docker registry
	ZebrunnerEcrRegistryUri = "public.ecr.aws/zebrunner"
)

var (
	VendorPrefix = "zebrunner"
	Conf         = Config{}
	RouterUUID   = "_uuid"
	ChildUUIDKey = "_childUuid"
	TaskIdKey    = "_taskId"
	SessionIdKey = "sessionId"
	Version      = os.Getenv("VERSION")
)

type Config struct {
	// AWS settings
	AwsRegion                       string
	AwsRetry                        int
	AwsCluster                      string
	AwsLinuxCapacityProvider        string
	AwsLinuxGenericCapacityProvider string
	AwsWinCapacityProvider          string
	AwsAccessKeyID                  string
	AwsSecretAccessKey              string
	AwsTaskRoleArn                  string
	AwsTargetGroup                  string
	AwsTargetId                     string
	E3SUrl                          string

	// Timeouts
	MaxIdleTimeout                time.Duration
	IdleTimeout                   time.Duration
	SessionDeleteTimeout          time.Duration
	ServiceStartupTimeout         time.Duration
	LostTaskCooldownTimeout       time.Duration
	InstanceCooldownTimeout       time.Duration
	ContainerInstanceInitTimeout  time.Duration
	MaxTimeout                    time.Duration
	TaskDefinitionsUpdateInterval time.Duration

	// External connections
	DbConnectionString          string
	RedisConnectionString       string
	RedisRemote                 bool
	DefinitionsConnectionString string

	ZebrunnerHost                string
	ZebrunnerIntegrationUser     string
	ZebrunnerIntegrationPassword string

	UsePublicIp          bool
	S3Bucket             string // For static artifacts
	S3Region             string
	S3ArtifactTags       utils.TagMap
	S3ArtifactTagFiles   string
	S3AwsAccessKeyID     string
	S3AwsSecretAccessKey string

	LogLevel       string
	RecorderLogLvl string
	AwsLogsGroup   string

	ReserveInstancesPercent float64
	ReserveMaxCapacity      int64

	ImageRepositories            string
	ExcludeBrowsers              string
	GenericExecutorImageProfiles string

	// Image overrides (full image URLs). Empty value keeps the built-in default.
	UploaderImage        string
	MitmImage            string
	RecorderImage        string
	CypressRecorderImage string
	CloneImage           string
	EntrypointImage      string
	MavenImage           string
	WinUploaderImage     string
	WinRecorderImage     string

	ProductionEnv bool
	SingleTenant  bool
	ExternalPort  int64

	OldAbortApi bool

	EcsTaskTags           utils.TagMap
	EcsTaskDefinitionTags utils.TagMap

	RootCACert string

	LogUnknownRoutes bool
}

func init() {
	flag.StringVar(&Conf.AwsRegion, "aws-region", "us-east-1", "AWS region name")
	flag.IntVar(&Conf.AwsRetry, "aws-retry", 10, "AWS client retry count")
	flag.StringVar(&Conf.AwsCluster, "aws-cluster", "esg", "AWS ECS cluster name")
	flag.StringVar(&Conf.AwsLinuxCapacityProvider, "aws-linux-capacity-provider", "esg-linux-capacityprovider", "AWS capacity provider for linux instances")
	flag.StringVar(&Conf.AwsLinuxGenericCapacityProvider, "aws-linux-generic-capacity-provider", "", "AWS capacity provider for generic linux instances")
	flag.StringVar(&Conf.AwsWinCapacityProvider, "aws-win-capacity-provider", "esg-win-capacityprovider", "AWS capacity provicer for windows instances")
	flag.StringVar(&Conf.AwsAccessKeyID, "aws-access-key-id", "", "Access key for AWS services")
	flag.StringVar(&Conf.AwsSecretAccessKey, "aws-secret-access-key", "", "Secret key for AWS services")
	flag.StringVar(&Conf.AwsTaskRoleArn, "aws-task-role-arn", "", "Role that would be assigned to all task's definitions")
	flag.StringVar(&Conf.AwsTargetGroup, "aws-target-group", "", "Application load balancer name")
	flag.StringVar(&Conf.AwsTargetId, "aws-target-id", "", "Instance ID or IP address for ELB target registration (use when static AWS credentials are configured)")
	flag.StringVar(&Conf.E3SUrl, "e3s-url", "", "e3s external url")

	flag.DurationVar(&Conf.MaxIdleTimeout, "max-idle-timeout", 20*time.Minute, "Maximum session idle timeout time that could be set by user's capabilities")
	flag.DurationVar(&Conf.IdleTimeout, "idle-timeout", 60*time.Second, "Session idle timeout in time.Duration format")
	flag.DurationVar(&Conf.SessionDeleteTimeout, "session-delete-timeout", 30*time.Second, "Session delete timeout in time.Duration format")
	flag.DurationVar(&Conf.ServiceStartupTimeout, "service-startup-timeout", 10*time.Minute, "Service startup timeout in time.Duration format")
	flag.DurationVar(&Conf.LostTaskCooldownTimeout, "lost-task-cooldown-timeout", 60*time.Minute, "Time after which an unknown (lost) task in ECS cluster will be removed in time.Duration format")
	flag.DurationVar(&Conf.InstanceCooldownTimeout, "instance-cooldown-timeout", 4*time.Minute, "Time after instance start when shutdown is prohibited on scale down in time.Duration format")
	flag.DurationVar(&Conf.ContainerInstanceInitTimeout, "container-instance-init-timeout", 10*time.Minute, "Time for ec2 instance after launch to initialize container-instance for asg in time.Duration format")
	flag.DurationVar(&Conf.MaxTimeout, "max-timeout", 24*time.Hour, "Maximum valid task/session timeout in time.Duration format")
	flag.DurationVar(&Conf.TaskDefinitionsUpdateInterval, "task-definitions-update-interval", 12*time.Hour, "Interval for updating task definitions in time.Duration format")

	flag.StringVar(&Conf.DbConnectionString, "db-connection", "localhost:5432", "Connection string for database")
	flag.StringVar(&Conf.RedisConnectionString, "elastic-cache", "localhost:6379", "Connection string for Session cache")
	flag.BoolVar(&Conf.RedisRemote, "cache-remote", false, "Is cache service deployed on remote instance")
	flag.StringVar(&Conf.DefinitionsConnectionString, "definitions-connection", "localhost:5555", "Connection string for task-definitions service")

	flag.StringVar(&Conf.ZebrunnerHost, "zebrunner-host", "", "Host for zebrunner integration for this environment")
	flag.StringVar(&Conf.ZebrunnerIntegrationUser, "zebrunner-integration-user", "", "User for zebrunner for current env")
	flag.StringVar(&Conf.ZebrunnerIntegrationPassword, "zebrunner-integration-password", "", "Password for zebrunner for current env")

	flag.BoolVar(&Conf.UsePublicIp, "use-public-ip", false, "Use or no public ip address for browser slave instances")
	flag.StringVar(&Conf.S3Bucket, "s3-bucket", "", "S3 Bucket name for pushing artifacts")
	flag.StringVar(&Conf.S3Region, "s3-region", "", "S3 Bucket region for pushing artifacts")
	flag.Var(&Conf.S3ArtifactTags, "s3-artifact-tags", "Tags to apply to S3 artifacts in key=value,key=value format")
	flag.StringVar(&Conf.S3ArtifactTagFiles, "s3-artifact-tag-files", "", "S3 artifacts to tag: all or comma-separated exact file names. If empty, no artifacts are tagged")
	flag.StringVar(&Conf.S3AwsAccessKeyID, "s3-aws-access-key-id", "", "Access key for S3 bucket")
	flag.StringVar(&Conf.S3AwsSecretAccessKey, "s3-aws-secret-access-key", "", "Secret key for S3 bucket")

	flag.StringVar(&Conf.LogLevel, "log-level", "info", "Desired log level. Valid levels: `panic`, `fatal`, `error`, `warning`, `info`, `debug`, `trace`")
	flag.StringVar(&Conf.AwsLogsGroup, "aws-logs-group", "", "Aws cloud watch logs group")

	flag.Float64Var(&Conf.ReserveInstancesPercent, "reserve-instances-percent", 0.25, "Reserved cluster capacity quota during scale up and down operations")
	flag.Int64Var(&Conf.ReserveMaxCapacity, "reserve-max-capacity", 5, "Reservation instance limit")

	flag.StringVar(&Conf.ImageRepositories, "image-repositories", "Zebrunner:chrome", "Pattern of supported browser images")
	flag.StringVar(&Conf.ExcludeBrowsers, "exclude-browsers", "", "Pattern for excluding browsers from available images")
	flag.StringVar(&Conf.GenericExecutorImageProfiles, "generic-executor-image-profiles", os.Getenv("GENERIC_EXECUTOR_IMAGE_PROFILES"), "JSON map of generic executor profiles to image name matchers")

	flag.StringVar(&Conf.UploaderImage, "uploader-image", "", "Override full image URL for the uploader container")
	flag.StringVar(&Conf.MitmImage, "mitm-image", "", "Override full image URL for the mitmproxy container")
	flag.StringVar(&Conf.RecorderImage, "recorder-image", "", "Override full image URL for the recorder container")
	flag.StringVar(&Conf.CypressRecorderImage, "cypress-recorder-image", "", "Override full image URL for the cypress recorder container")
	flag.StringVar(&Conf.CloneImage, "clone-image", "", "Override full image URL for the git clone container")
	flag.StringVar(&Conf.EntrypointImage, "entrypoint-image", "", "Override full image URL for the entrypoint container")
	flag.StringVar(&Conf.MavenImage, "maven-image", "", "Override full image URL for the maven (m2-repo-carina) container")
	flag.StringVar(&Conf.WinUploaderImage, "win-uploader-image", "", "Override full image URL for the windows uploader container")
	flag.StringVar(&Conf.WinRecorderImage, "win-recorder-image", "", "Override full image URL for the windows recorder container")

	flag.BoolVar(&Conf.SingleTenant, "single-tenant", false, "Single tenant mode")
	flag.BoolVar(&Conf.ProductionEnv, "production-env", true, "Service configuration mode")
	flag.Int64Var(&Conf.ExternalPort, "external-port", 0, "Router's external listening port")

	flag.BoolVar(&Conf.OldAbortApi, "old-abort-api", false, "Usage of reporting's old api abort path")

	flag.Var(&Conf.EcsTaskTags, "ecs-task-tags", "Tags to apply to ECS tasks (RunTask) in key=value,key=value format")
	flag.Var(&Conf.EcsTaskDefinitionTags, "ecs-task-definition-tags", "Tags to apply to ECS task definitions in key=value,key=value format. If 'Name' is not provided, defaults to family:revision")

	flag.BoolVar(&Conf.LogUnknownRoutes, "log-unknown-routes", false, "Log requests to unknown routes as scanner_probe or unknown_route security events")
	flag.StringVar(&Conf.RootCACert, "root-ca-cert", "", "Default base64-encoded PEM CA certificate injected into browser containers. Can be overridden per-session via zebrunner:options.rootCACert capability")
}

func LoadFromEnv() {
	secrets := map[string]struct {
		env    string
		target *string
	}{
		"db-connection":                  {"DATABASE", &Conf.DbConnectionString},
		"aws-secret-access-key":          {"AWS_SECRET_ACCESS_KEY", &Conf.AwsSecretAccessKey},
		"s3-aws-secret-access-key":       {"S3_AWS_SECRET_ACCESS_KEY", &Conf.S3AwsSecretAccessKey},
		"zebrunner-integration-password": {"ZEBRUNNER_INTEGRATION_PASSWORD", &Conf.ZebrunnerIntegrationPassword},
	}
	settings := map[string]string{
		"s3-artifact-tags":      "S3_ARTIFACT_TAGS",
		"s3-artifact-tag-files": "S3_ARTIFACT_TAG_FILES",
	}

	flag.Visit(func(f *flag.Flag) {
		delete(secrets, f.Name)
		delete(settings, f.Name)
	})

	for _, secret := range secrets {
		if value := os.Getenv(secret.env); value != "" {
			*secret.target = value
		}
	}
	for name, env := range settings {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			if err := flag.Set(name, value); err != nil {
				logrus.WithError(err).Fatalf("Invalid %s", env)
			}
		}
	}

	files := strings.Split(Conf.S3ArtifactTagFiles, ",")
	for i := range files {
		files[i] = strings.TrimSpace(files[i])
	}
	Conf.S3ArtifactTagFiles = strings.Join(files, ",")
}

// When static credentials are provided, IMDS calls should be skipped.
func (c *Config) HasStaticCredentials() bool {
	return c.AwsAccessKeyID != "" && c.AwsSecretAccessKey != ""
}

func (c *Config) ParseLogLevel() logrus.Level {
	c.RecorderLogLvl = "debug"
	switch c.LogLevel {
	case "panic":
		return logrus.PanicLevel
	case "fatal":
		return logrus.FatalLevel
	case "error":
		return logrus.ErrorLevel
	case "warning":
		return logrus.WarnLevel
	case "info":
		c.RecorderLogLvl = "info"
		return logrus.InfoLevel
	case "debug":
		return logrus.DebugLevel
	case "trace":
		return logrus.TraceLevel
	default:
		if c.LogLevel != "" {
			logrus.WithField("logLevel", c.LogLevel).Warn("Unknown LOG_LEVEL, using info")
		}
		c.RecorderLogLvl = "info"
		return logrus.InfoLevel
	}
}
