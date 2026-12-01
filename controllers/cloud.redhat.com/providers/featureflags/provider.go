package featureflags

import (
	"fmt"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/clowderconfig"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/errors"
	p "github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers"
)

// DefaultImageFeatureFlagsUnleash defines the default Unleash server image for feature flags
var DefaultImageFeatureFlagsUnleash = "quay.io/redhat-services-prod/app-sre-tenant/unleash-master/unleash-master:ff35f20"

// GetFeatureFlagsUnleashImage returns the Unleash feature flags image for the environment
func GetFeatureFlagsUnleashImage(env *crd.ClowdEnvironment) string {
	if env.Spec.Providers.FeatureFlags.Images.Unleash != "" {
		return env.Spec.Providers.FeatureFlags.Images.Unleash
	}
	if clowderconfig.LoadedConfig.Images.FeatureFlagsUnleash != "" {
		return clowderconfig.LoadedConfig.Images.FeatureFlagsUnleash
	}
	return DefaultImageFeatureFlagsUnleash
}

// ProvName identifies the featureflags provider.
var ProvName = "featureflags"

// GetFeatureFlags returns the correct feature flags provider based on the environment.
func GetFeatureFlags(c *p.Provider) (p.ClowderProvider, error) {
	ffMode := c.Env.Spec.Providers.FeatureFlags.Mode
	switch ffMode {
	case "local":
		return NewLocalFeatureFlagsProvider(c)
	case "app-interface":
		return NewAppInterfaceFeatureFlagsProvider(c)
	case "none", "":
		return NewNoneFeatureFlagsProvider(c)
	default:
		errStr := fmt.Sprintf("No matching featureflags mode for %s", ffMode)
		return nil, errors.NewClowderError(errStr)
	}
}

func init() {
	p.ProvidersRegistration.Register(GetFeatureFlags, 5, ProvName)
}
