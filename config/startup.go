package config

import (
	"net/url"

	"github.com/sirupsen/logrus"
)

func (c *Config) LogStartup(service string) {
	logrus.WithFields(logrus.Fields{
		"version":  Version,
		"logLevel": logrus.GetLevel(),
		"cluster":  c.AwsCluster,
		"region":   c.AwsRegion,
	}).Infof("Starting %s", service)
}

func (c *Config) CheckZebrunnerSettings() {
	if c.ZebrunnerHost == "" {
		logrus.Info("Zebrunner integration is disabled because ZEBRUNNER_HOST is not set")
		return
	}
	if parsed, err := url.ParseRequestURI(c.ZebrunnerHost); err != nil || parsed.Host == "" {
		logrus.Warn("ZEBRUNNER_HOST is not a valid URL, Zebrunner will not receive launch updates")
	}
	if c.ZebrunnerIntegrationUser == "" || c.ZebrunnerIntegrationPassword == "" {
		logrus.Warn("Zebrunner credentials are not set, Zebrunner will reject launch updates")
	}
}

func (c *Config) CheckArtifactSettings() {
	if c.S3Bucket == "" {
		logrus.Warn("S3_BUCKET is not set, session logs and videos will not be available")
	}
}

func (c *Config) CheckCapacityProviders(available func(string) bool) {
	if !available(c.AwsLinuxCapacityProvider) {
		logrus.WithField("capacityProvider", c.AwsLinuxCapacityProvider).Warn("The Linux ECS capacity provider was not found in the ECS cluster, Linux browsers cannot start. Check AWS_LINUX_CAPACITY_PROVIDER")
	}
	if name := c.AwsLinuxGenericCapacityProvider; name == "" {
		logrus.WithField("capacityProvider", c.AwsLinuxCapacityProvider).Info("Test executors use the Linux ECS capacity provider because AWS_LINUX_GENERIC_CAPACITY_PROVIDER is not set")
	} else if !available(name) {
		logrus.WithField("capacityProvider", name).Warn("The ECS capacity provider set in AWS_LINUX_GENERIC_CAPACITY_PROVIDER was not found in the ECS cluster, test executors cannot start")
	}
	if !available(c.AwsWinCapacityProvider) {
		logrus.WithField("capacityProvider", c.AwsWinCapacityProvider).Info("The Windows ECS capacity provider was not found in the ECS cluster. This is fine if you do not use Windows browsers")
	}
}
