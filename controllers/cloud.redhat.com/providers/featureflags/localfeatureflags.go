package featureflags

import (
	"fmt"
	"net/url"
	"strings"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/clowderconfig"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/config"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/errors"
	obj "github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/object"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/sizing"
	provutils "github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/utils"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	rc "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	"github.com/RedHatInsights/rhc-osdk-utils/utils"
)

const featureFlagsPort = 4242

// LocalFFDeployment is the ident referring to the local Feature Flags deployment object.
var LocalFFDeployment = rc.NewSingleResourceIdent(ProvName, "ff_deployment", &apps.Deployment{})

// LocalFFService is the ident referring to the local Feature Flags service object.
var LocalFFService = rc.NewSingleResourceIdent(ProvName, "ff_service", &core.Service{})

// LocalFFIngress is the ident referring to the local Feature Flags ingress object.
var LocalFFIngress = rc.NewSingleResourceIdent(ProvName, "ff_ingress", &networking.Ingress{})

// LocalFFSecret is the ident referring to the local Feature Flags secret object.
var LocalFFSecret = rc.NewSingleResourceIdent(ProvName, "ff_secret", &core.Secret{})

// LocalFFDBDeployment is the ident referring to the local Feature Flags DB deployment object.
var LocalFFDBDeployment = rc.NewSingleResourceIdent(ProvName, "ff_db_deployment", &apps.Deployment{})

// LocalFFDBService is the ident referring to the local Feature Flags DB service object.
var LocalFFDBService = rc.NewSingleResourceIdent(ProvName, "ff_db_service", &core.Service{})

// LocalFFDBPVC is the ident referring to the local Feature Flags DB PVC object.
var LocalFFDBPVC = rc.NewSingleResourceIdent(ProvName, "ff_db_pvc", &core.PersistentVolumeClaim{})

// LocalFFDBSecret is the ident referring to the local Feature Flags DB secret object.
var LocalFFDBSecret = rc.NewSingleResourceIdent(ProvName, "ff_db_secret", &core.Secret{})

type localFeatureFlagsProvider struct {
	providers.Provider
}

// NewLocalFeatureFlagsProvider returns a new local featureflags provider object.
func NewLocalFeatureFlagsProvider(p *providers.Provider) (providers.ClowderProvider, error) {
	p.Cache.AddPossibleGVKFromIdent(
		LocalFFDeployment,
		LocalFFService,
		LocalFFIngress,
		LocalFFSecret,
		LocalFFDBDeployment,
		LocalFFDBService,
		LocalFFDBPVC,
		LocalFFDBSecret,
	)
	return &localFeatureFlagsProvider{Provider: *p}, nil
}

func (ff *localFeatureFlagsProvider) EnvProvide() error {

	dataInit := createDefaultFFSecMap

	namespacedName := providers.GetNamespacedName(ff.Env, "featureflags")

	_, err := providers.MakeOrGetSecret(ff.Env, ff.Cache, LocalFFSecret, namespacedName, dataInit)
	if err != nil {
		raisedErr := errors.Wrap("Couldn't set/get secret", err)
		raisedErr.Requeue = true
		return raisedErr
	}

	objList := []rc.ResourceIdent{
		LocalFFDeployment,
		LocalFFService,
	}

	if err := providers.CachedMakeComponent(ff, objList, ff.Env, "featureflags", makeLocalFeatureFlags, false); err != nil {
		return err
	}

	namespacedNameDb := types.NamespacedName{
		Name:      "featureflags-db",
		Namespace: ff.Env.Status.TargetNamespace,
	}

	dd := &apps.Deployment{}
	if err := ff.Cache.Create(LocalFFDBDeployment, namespacedNameDb, dd); err != nil {
		return err
	}

	dbCfg := config.DatabaseConfig{}

	password, err := utils.RandPassword(16, provutils.RCharSet)
	if err != nil {
		return errors.Wrap("password generate failed", err)
	}

	pgPassword, err := utils.RandPassword(16, provutils.RCharSet)
	if err != nil {
		return errors.Wrap("pgPassword generate failed", err)
	}

	username := utils.RandString(16)
	hostname := fmt.Sprintf("%v.%v.svc", namespacedNameDb.Name, namespacedNameDb.Namespace)
	passwordEncode := url.QueryEscape(password)
	connectionURL := fmt.Sprintf("postgres://%s:%s@%s/%s", username, passwordEncode, hostname, "unleash")

	dataInitDb := func() map[string]string {

		return map[string]string{
			"hostname":      hostname,
			"port":          "5432",
			"username":      username,
			"password":      password,
			"pgPass":        pgPassword,
			"name":          "unleash",
			"connectionURL": connectionURL,
		}
	}

	secMapDb, err := providers.MakeOrGetSecret(ff.Env, ff.Cache, LocalFFDBSecret, namespacedNameDb, dataInitDb)
	if err != nil {
		return errors.Wrap("Couldn't set/get secret", err)
	}

	err = dbCfg.Populate(secMapDb)
	if err != nil {
		return errors.Wrap("couldn't convert to int", err)
	}
	dbCfg.AdminUsername = "postgres"

	labels := &map[string]string{"sub": "feature_flags"}

	res := core.ResourceRequirements{
		Limits: core.ResourceList{
			"memory": resource.MustParse("200Mi"),
			"cpu":    resource.MustParse("100m"),
		},
		Requests: core.ResourceList{
			"memory": resource.MustParse("100Mi"),
			"cpu":    resource.MustParse("50m"),
		},
	}

	dbImage, err := provutils.GetDefaultDatabaseImage(16, false)
	if err != nil {
		return err
	}

	provutils.MakeLocalDB(dd, namespacedNameDb, ff.Env, labels, &dbCfg, dbImage, ff.Env.Spec.Providers.FeatureFlags.PVC, "unleash", &res)

	if err = ff.Cache.Update(LocalFFDBDeployment, dd); err != nil {
		return err
	}

	s := &core.Service{}
	if err := ff.Cache.Create(LocalFFDBService, namespacedNameDb, s); err != nil {
		return err
	}

	provutils.MakeLocalDBService(s, namespacedNameDb, ff.Env, labels)

	if err = ff.Cache.Update(LocalFFDBService, s); err != nil {
		return err
	}

	if ff.Env.Spec.Providers.FeatureFlags.PVC {
		pvc := &core.PersistentVolumeClaim{}
		if err = ff.Cache.Create(LocalFFDBPVC, namespacedNameDb, pvc); err != nil {
			return err
		}

		provutils.MakeLocalDBPVC(pvc, namespacedNameDb, ff.Env, sizing.GetDefaultVolCapacity())

		if err = ff.Cache.Update(LocalFFDBPVC, pvc); err != nil {
			return err
		}
	}

	if err := makeLocalFFIngress(ff); err != nil {
		return err
	}

	return nil
}

func createDefaultFFSecMap() map[string]string {
	return map[string]string{
		"adminAccessToken":  "*:*." + utils.RandHexString(32),
		"clientAccessToken": "default:development." + utils.RandHexString(32),
	}
}

// CreateDatabase ensures a database is created for the given app.  The
// namespaced name passed in must be the actual name of the db resources
func (ff *localFeatureFlagsProvider) Provide(_ *crd.ClowdApp) error {

	secret := &core.Secret{}
	nn := providers.GetNamespacedName(ff.Env, "featureflags")

	if err := ff.Client.Get(ff.Ctx, nn, secret); err != nil {
		return err
	}

	ff.Config.FeatureFlags = &config.FeatureFlagsConfig{
		Hostname:          fmt.Sprintf("%s-featureflags.%s.svc", ff.Env.Name, ff.Env.Status.TargetNamespace),
		Port:              4242,
		Scheme:            config.FeatureFlagsConfigSchemeHttp,
		ClientAccessToken: utils.StringPtr(string(secret.Data["clientAccessToken"])),
	}

	return nil
}

func makeLocalFFIngress(ff *localFeatureFlagsProvider) error {
	nn := providers.GetNamespacedName(ff.Env, "featureflags")

	// Web provider (order 1) only sets the hostname in local mode; generate it if still empty.
	if ff.Env.Status.Hostname == "" {
		ff.Env.Status.Hostname = ff.Env.GenerateHostname(ff.Ctx, ff.Client, ff.Log, !clowderconfig.LoadedConfig.Features.DisableRandomRoutes)
		if err := ff.Client.Status().Update(ff.Ctx, ff.Env); err != nil {
			return err
		}
	}

	ingress := &networking.Ingress{}
	if err := ff.Cache.Create(LocalFFIngress, nn, ingress); err != nil {
		return err
	}

	labels := ff.Env.GetLabels()
	labeler := utils.MakeLabeler(nn, labels, ff.Env)
	labeler(ingress)

	ingressClass := ff.Env.Spec.Providers.Web.IngressClass
	if ingressClass == "" {
		ingressClass = "nginx"
	}

	prefixPathType := networking.PathTypePrefix
	ingress.Spec = networking.IngressSpec{
		TLS: []networking.IngressTLS{{
			Hosts: []string{},
		}},
		IngressClassName: &ingressClass,
		Rules: []networking.IngressRule{{
			Host: getFeatureFlagsHostname(ff.Env.Status.Hostname),
			IngressRuleValue: networking.IngressRuleValue{
				HTTP: &networking.HTTPIngressRuleValue{
					Paths: []networking.HTTPIngressPath{
						makeFFIngressPath("/", nn.Name, &prefixPathType),
					},
				},
			},
		}},
	}

	if err := ff.Cache.Update(LocalFFIngress, ingress); err != nil {
		return err
	}
	return nil
}

// getFeatureFlagsHostname derives a dedicated host, e.g. foo.apps.example.com -> foo-featureflags.apps.example.com
// (same scheme as the keycloak "-auth" host in the web provider).
func getFeatureFlagsHostname(hostname string) string {
	hostComponents := strings.Split(hostname, ".")
	hostComponents[0] += "-featureflags"
	return strings.Join(hostComponents, ".")
}

func makeFFIngressPath(path, svc string, pt *networking.PathType) networking.HTTPIngressPath {
	return networking.HTTPIngressPath{
		Path:     path,
		PathType: pt,
		Backend: networking.IngressBackend{
			Service: &networking.IngressServiceBackend{
				Name: svc,
				Port: networking.ServiceBackendPort{Name: "featureflags"},
			},
		},
	}
}

func makeLocalFeatureFlags(_ *crd.ClowdEnvironment, o obj.ClowdObject, objMap providers.ObjectMap, _ bool, nodePort bool) error {
	nn := providers.GetNamespacedName(o, "featureflags")

	dd := objMap[LocalFFDeployment].(*apps.Deployment)
	svc := objMap[LocalFFService].(*core.Service)

	labels := o.GetLabels()
	labels["env-app"] = nn.Name
	labels["service"] = "featureflags"
	labeler := utils.MakeLabeler(nn, labels, o)

	labeler(dd)

	replicas := int32(1)

	dd.Spec.Replicas = &replicas
	dd.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}

	dd.Spec.Template.Labels = labels

	port := int32(featureFlagsPort)

	envVars := []core.EnvVar{
		{
			Name:  "DATABASE_SSL",
			Value: "false",
		},
		// The app-sre unleash image refuses to start without Keycloak settings. They are only
		// used for UI SSO login; API token auth works without a real Keycloak.
		{Name: "KC_ISSUER", Value: "http://localhost/keycloak-unused"},
		{Name: "KC_CLIENT_ID", Value: "unused"},
		{Name: "KC_CLIENT_SECRET", Value: "unused"},
	}

	envVars = provutils.AppendEnvVarsFromSecret(envVars, "featureflags-db",
		provutils.NewSecretEnvVar("DATABASE_URL", "connectionURL"),
		// Also required at startup by the app-sre unleash image.
		provutils.NewSecretEnvVar("DATABASE_HOST", "hostname"),
		provutils.NewSecretEnvVar("DATABASE_USERNAME", "username"),
		provutils.NewSecretEnvVar("DATABASE_PASSWORD", "password"),
		provutils.NewSecretEnvVar("DATABASE_NAME", "name"),
	)
	envVars = provutils.AppendEnvVarsFromSecret(envVars, nn.Name,
		provutils.NewSecretEnvVar("INIT_CLIENT_API_TOKENS", "clientAccessToken"),
		provutils.NewSecretEnvVar("INIT_ADMIN_API_TOKENS", "adminAccessToken"),
	)

	ports := []core.ContainerPort{{
		Name:          "service",
		ContainerPort: port,
		Protocol:      "TCP",
	}}

	probeHandler := core.ProbeHandler{
		HTTPGet: &core.HTTPGetAction{
			Path: "/health",
			Port: intstr.IntOrString{
				Type:   intstr.Int,
				IntVal: featureFlagsPort,
			},
		},
	}

	livenessProbe := core.Probe{
		ProbeHandler:        probeHandler,
		InitialDelaySeconds: 20,
		TimeoutSeconds:      4,
		PeriodSeconds:       10,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}
	readinessProbe := core.Probe{
		ProbeHandler:        probeHandler,
		InitialDelaySeconds: 40,
		TimeoutSeconds:      4,
		PeriodSeconds:       10,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}

	env, ok := o.(*crd.ClowdEnvironment)
	if !ok {
		return fmt.Errorf("could not get env")
	}

	dbImage, err := provutils.GetDefaultDatabaseImage(16, false)
	if err != nil {
		return fmt.Errorf("could not get db image for init container: %w", err)
	}

	initEnvVars := provutils.AppendEnvVarsFromSecret([]core.EnvVar{}, "featureflags-db",
		provutils.NewSecretEnvVar("PGHOST", "hostname"),
		provutils.NewSecretEnvVar("PGPORT", "port"),
		provutils.NewSecretEnvVar("PGUSER", "username"),
	)

	initContainer := core.Container{
		Name:            "wait-for-db",
		Image:           dbImage,
		ImagePullPolicy: core.PullIfNotPresent,
		Command: []string{
			"sh", "-c",
			"until pg_isready; do echo waiting for featureflags-db; sleep 2; done",
		},
		Env: initEnvVars,
		Resources: core.ResourceRequirements{
			Limits: core.ResourceList{
				"memory": resource.MustParse("64Mi"),
				"cpu":    resource.MustParse("50m"),
			},
			Requests: core.ResourceList{
				"memory": resource.MustParse("32Mi"),
				"cpu":    resource.MustParse("10m"),
			},
		},
	}

	c := core.Container{
		Name:                     nn.Name,
		Image:                    GetFeatureFlagsUnleashImage(env),
		Env:                      envVars,
		Ports:                    ports,
		LivenessProbe:            &livenessProbe,
		ReadinessProbe:           &readinessProbe,
		TerminationMessagePath:   "/dev/termination-log",
		TerminationMessagePolicy: core.TerminationMessageReadFile,
		ImagePullPolicy:          core.PullIfNotPresent,
		Resources: core.ResourceRequirements{
			Limits: core.ResourceList{
				"memory": resource.MustParse("200Mi"),
				"cpu":    resource.MustParse("100m"),
			},
			Requests: core.ResourceList{
				"memory": resource.MustParse("100Mi"),
				"cpu":    resource.MustParse("50m"),
			},
		},
	}

	dd.Spec.Template.Spec.InitContainers = []core.Container{initContainer}
	dd.Spec.Template.Spec.Containers = []core.Container{c}
	dd.Spec.Template.SetLabels(labels)

	servicePorts := []core.ServicePort{{
		Name:       "featureflags",
		Port:       port,
		Protocol:   "TCP",
		TargetPort: intstr.FromInt(int(port)),
	}}

	utils.MakeService(svc, nn, labels, servicePorts, o, nodePort)
	return nil
}
