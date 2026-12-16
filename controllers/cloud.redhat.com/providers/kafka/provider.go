package kafka

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	cyndi "github.com/RedHatInsights/cyndi-operator/api/v1alpha1"
	strimzi "github.com/RedHatInsights/strimzi-client-go/apis/kafka.strimzi.io/v1beta2"
	core "k8s.io/api/core/v1"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"

	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/config"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/errors"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/pullsecrets"

	rc "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	"github.com/RedHatInsights/rhc-osdk-utils/utils"
)

type providerInterface interface {
	providers.RootProvider
	GetProvider() *providers.Provider
	KafkaTopicName(topic crd.KafkaTopicSpec, namespace ...string) (string, error)
	KafkaName() string
	KafkaNamespace() string
	getConnectClusterUserName() string
	getBootstrapServersString() string
	connectConfig(*apiextensions.JSON) error
	connectTopics() kafkaConnectTopics
	getKafkaConnectTrustedCertSecretName() (string, error)
}

// kafkaConnectTopics defines the Kafka Connect worker settings that Strimzi
// >= 0.49.0 prefers as top-level KafkaConnect spec fields instead of entries in
// spec.config, where they are deprecated. Older operators prune these fields,
// so the deprecated spec.config keys are emitted alongside for compatibility.
type kafkaConnectTopics struct {
	GroupID            string
	ConfigStorageTopic string
	OffsetStorageTopic string
	StatusStorageTopic string
}

type rootKafkaProvider struct {
	providers.Provider
}

// DefaultImageKafkaConnect defines the default Kafka Connect image
var DefaultImageKafkaConnect = "quay.io/redhat-services-prod/hcm-eng-prod-tenant/kafka-connect/kafka-connect:latest"

// connectFieldsAppliedOnce tracks whether the top-level KafkaConnect worker
// fields have been applied at least once, so the provider can detect operators
// that prune them (Strimzi < 0.49.0) and stop re-sending a no-op update on
// every reconciliation.
var connectFieldsAppliedOnce atomic.Bool

// ProvName is the name/ident of the provider
var ProvName = "kafka"

// CyndiPipeline identifies the main cyndi pipeline object.
var CyndiPipeline = rc.NewSingleResourceIdent(ProvName, "cyndi_pipeline", &cyndi.CyndiPipeline{})

// CyndiAppSecret identifies the cyndi app secret object.
var CyndiAppSecret = rc.NewSingleResourceIdent(ProvName, "cyndi_app_secret", &core.Secret{})

// CyndiHostInventoryAppSecret identifies the cyndi host-inventory app secret object.
var CyndiHostInventoryAppSecret = rc.NewSingleResourceIdent(ProvName, "cyndi_host_inventory_secret", &core.Secret{})

// CyndiConfigMap is the resource ident for a CyndiConfigMap object.
var CyndiConfigMap = rc.NewSingleResourceIdent(ProvName, "cyndi_config_map", &core.ConfigMap{}, rc.ResourceOptions{WriteNow: true})

// KafkaTopic is the resource ident for a KafkaTopic object.
var KafkaTopic = rc.NewSingleResourceIdent(ProvName, "kafka_topic", &strimzi.KafkaTopic{}, rc.ResourceOptions{WriteNow: true})

// KafkaConnect is the resource ident for a KafkaConnect object. It must not be
// instant-applied: the Kafka Connect operator reconciles on create and a
// partially-populated spec would be rendered into the worker configuration,
// wedging the reconcile for its readiness timeout. The full spec is applied at
// the end of reconciliation instead.
var KafkaConnect = rc.NewSingleResourceIdent(ProvName, "kafka_connect", &strimzi.KafkaConnect{})

// KafkaNodePool is the resource ident for a KafkaNodePool object.
var KafkaNodePool = rc.NewSingleResourceIdent(ProvName, "kafka_node_pool", &strimzi.KafkaNodePool{}, rc.ResourceOptions{WriteNow: true})

// GetKafka returns the correct kafka provider based on the environment.
func GetKafka(c *providers.Provider) (providers.ClowderProvider, error) {
	c.Env.ConvertDeprecatedKafkaSpec()
	kafkaMode := c.Env.Spec.Providers.Kafka.Mode
	switch kafkaMode {
	case "operator":
		return NewStrimzi(c)
	case "app-interface":
		return NewAppInterface(c)
	case "managed":
		return NewManagedKafka(c)
	case "ephem-msk":
		return NewMSK(c)
	case "none", "":
		return NewNoneKafka(c)
	default:
		errStr := fmt.Sprintf("No matching kafka mode for %s", kafkaMode)
		return nil, errors.NewClowderError(errStr)
	}
}

func getKafkaUsername(env *crd.ClowdEnvironment, app *crd.ClowdApp) string {
	return fmt.Sprintf("%s-%s", env.Name, app.Name)
}

func getKafkaName(e *crd.ClowdEnvironment) string {
	if e.Spec.Providers.Kafka.Cluster.Name == "" {
		// historically this function returned <ClowdEnvironment Name>-<UID> for uniqueness
		// but affects ClowdApp consumers that need a predictable naming convention to create
		// other Kafka related resources (Users, Connectors, etc)
		// Instead, we return the env name which is unique enough since objects are namespaced
		return e.Name
	}
	return e.Spec.Providers.Kafka.Cluster.Name
}

func getKafkaNamespace(e *crd.ClowdEnvironment) string {
	if e.Spec.Providers.Kafka.Cluster.Namespace == "" {
		return e.Status.TargetNamespace
	}
	return e.Spec.Providers.Kafka.Cluster.Namespace
}

func getConnectNamespace(env *crd.ClowdEnvironment) string {
	if env.Spec.Providers.Kafka.Connect.Namespace == "" {
		return getKafkaNamespace(env)
	}
	return env.Spec.Providers.Kafka.Connect.Namespace
}

func getConnectClusterName(env *crd.ClowdEnvironment) string {
	if env.Spec.Providers.Kafka.Connect.Name == "" {
		return getKafkaName(env)
	}
	return env.Spec.Providers.Kafka.Connect.Name
}

func init() {
	providers.ProvidersRegistration.Register(GetKafka, 6, ProvName)
}

func processTopics(s providerInterface, app *crd.ClowdApp) error {
	topicConfig := []config.TopicConfig{}

	appList, err := s.GetEnv().GetAppsInEnv(s.GetCtx(), s.GetClient())

	if err != nil {
		return errors.Wrap("Topic creation failed: Error listing apps", err)
	}

	for _, topic := range app.Spec.KafkaTopics {
		k := &strimzi.KafkaTopic{}

		topicName, err := s.KafkaTopicName(topic, app.Namespace)
		if err != nil {
			return err
		}

		knn := types.NamespacedName{
			Namespace: s.KafkaNamespace(),
			Name:      topicName,
		}

		if err := s.GetCache().Create(KafkaTopic, knn, k); err != nil {
			return err
		}

		labels := providers.Labels{
			"strimzi.io/cluster": s.KafkaName(),
			"env":                app.Spec.EnvName,
			// If we label it with the app name, since app names should be
			// unique? can we use for delete selector?
		}

		k.SetName(topicName)
		k.SetNamespace(s.KafkaNamespace())
		// the ClowdEnvironment is the owner of this topic
		k.SetOwnerReferences([]metav1.OwnerReference{s.GetEnv().MakeOwnerReference()})
		k.SetLabels(labels)

		k.Spec = &strimzi.KafkaTopicSpec{}

		if err := processTopicValues(k, s.GetEnv(), appList, topic); err != nil {
			return err
		}

		if err := s.GetCache().Update(KafkaTopic, k); err != nil {
			return err
		}

		topicConfig = append(
			topicConfig,
			config.TopicConfig{Name: topicName, RequestedName: topic.TopicName},
		)
	}

	s.GetConfig().Kafka.Topics = topicConfig

	return nil
}

func processTopicValues(
	k *strimzi.KafkaTopic,
	env *crd.ClowdEnvironment,
	appList *crd.ClowdAppList,
	topic crd.KafkaTopicSpec,
) error {

	keys := map[string][]string{}
	replicaValList := []string{}
	partitionValList := []string{}

	for _, iapp := range appList.Items {
		if iapp.Spec.KafkaTopics != nil {
			for _, itopic := range iapp.Spec.KafkaTopics {
				if itopic.TopicName != topic.TopicName {
					// Only consider a topic that matches the name
					continue
				}
				replicaValList = append(replicaValList, strconv.Itoa(int(itopic.Replicas)))
				partitionValList = append(partitionValList, strconv.Itoa(int(itopic.Partitions)))
				for key := range itopic.Config {
					if _, ok := keys[key]; !ok {
						keys[key] = []string{}
					}
					keys[key] = append(keys[key], itopic.Config[key])
				}
			}
		}
	}

	jsonData := "{"

	for key, valList := range keys {
		f, ok := conversionMap[key]
		if ok {
			out, _ := f(valList)
			jsonData = fmt.Sprintf("%s\"%s\":\"%s\",", jsonData, key, out)
		} else {
			return errors.NewClowderError(fmt.Sprintf("no conversion type for %s", key))
		}
	}

	if len(jsonData) > 1 {
		jsonData = jsonData[0 : len(jsonData)-1]
	}
	jsonData += "}"

	var config apiextensions.JSON

	err := config.UnmarshalJSON([]byte(jsonData))

	if err != nil {
		return err

	}

	k.Spec.Config = &config

	if len(replicaValList) > 0 {
		maxReplicas, err := utils.IntMax(replicaValList)
		if err != nil {
			return errors.NewClowderError(fmt.Sprintf("could not compute max for %v", replicaValList))
		}
		maxReplicasInt, err := strconv.Atoi(maxReplicas)
		if err != nil {
			return errors.NewClowderError(fmt.Sprintf("could not convert string to int32 for %v", maxReplicas))
		}
		k.Spec.Replicas = utils.Int32Ptr(int(maxReplicasInt))
		if *k.Spec.Replicas < int32(1) {
			// if unset, default to 3
			k.Spec.Replicas = utils.Int32Ptr(3)
		}
	}

	if len(partitionValList) > 0 {
		maxPartitions, err := utils.IntMax(partitionValList)
		if err != nil {
			return errors.NewClowderError(fmt.Sprintf("could not compute max for %v", partitionValList))
		}
		maxPartitionsInt, err := strconv.Atoi(maxPartitions)
		if err != nil {
			return errors.NewClowderError(fmt.Sprintf("could not convert to string to int32 for %v", maxPartitions))
		}
		k.Spec.Partitions = utils.Int32Ptr(int(maxPartitionsInt))
		if *k.Spec.Partitions < int32(1) {
			// if unset, default to 3
			k.Spec.Partitions = utils.Int32Ptr(3)
		}
	}

	if env.Spec.Providers.Kafka.Cluster.Replicas < int32(1) {
		k.Spec.Replicas = utils.Int32Ptr(1)
	} else if env.Spec.Providers.Kafka.Cluster.Replicas < *k.Spec.Replicas {
		k.Spec.Replicas = &env.Spec.Providers.Kafka.Cluster.Replicas
	}

	return nil
}

func configureKafkaConnectCluster(s providerInterface) error {
	var kcRequests, kcLimits apiextensions.JSON

	// default values for config/requests/limits in Strimzi resource specs
	err := kcRequests.UnmarshalJSON([]byte(`{
        "cpu": "200m",
        "memory": "2Gi"
	}`))
	if err != nil {
		return fmt.Errorf("could not unmarshal kcRequests: %w", err)
	}

	err = kcLimits.UnmarshalJSON([]byte(`{
        "cpu": "500m",
        "memory": "2Gi"
	}`))
	if err != nil {
		return fmt.Errorf("could not unmarshal kcLimits: %w", err)
	}

	// check if defaults have been overridden in ClowdEnvironment
	if s.GetEnv().Spec.Providers.Kafka.Connect.Resources.Requests != nil {
		kcRequests = *s.GetEnv().Spec.Providers.Kafka.Connect.Resources.Requests
	}
	if s.GetEnv().Spec.Providers.Kafka.Connect.Resources.Limits != nil {
		kcLimits = *s.GetEnv().Spec.Providers.Kafka.Connect.Resources.Limits
	}

	clusterNN := types.NamespacedName{
		Namespace: getConnectNamespace(s.GetEnv()),
		Name:      getConnectClusterName(s.GetEnv()),
	}

	k := &strimzi.KafkaConnect{}

	if err := s.GetCache().Create(KafkaConnect, clusterNN, k); err != nil {
		return err
	}

	// ensure that connect cluster of this same name but labelled for different env does not exist
	if envLabel, ok := k.GetLabels()["env"]; ok {
		if envLabel != s.GetEnv().Name {
			return fmt.Errorf(
				"kafka connect cluster named '%s' found in ns '%s' but tied to env '%s'",
				clusterNN.Name, clusterNN.Namespace, envLabel,
			)
		}
	}

	// capture the pre-existing spec (if any) before overwriting it
	liveSpec := k.Spec

	// populate options from the kafka provider's KafkaConnectClusterOptions
	replicas := s.GetEnv().Spec.Providers.Kafka.Connect.Replicas
	if replicas < int32(1) {
		replicas = int32(1)
	}

	version := s.GetEnv().Spec.Providers.Kafka.Connect.Version
	if version == "" {
		version = "3.8.0"
	}

	image := s.GetEnv().Spec.Providers.Kafka.Connect.Image
	if image == "" {
		image = DefaultImageKafkaConnect
	}

	var config apiextensions.JSON

	err = s.connectConfig(&config)
	if err != nil {
		return fmt.Errorf("could not unmarshal config: %w", err)
	}

	topics := s.connectTopics()

	// Only emit the top-level worker fields when the operator supports them. Operators
	// older than Strimzi 0.49.0 prune these fields on apply, so emitting them makes
	// every reconciliation a no-op update (and each such update re-triggers the
	// operator's own reconcile). After the first apply, an empty GroupID on the live
	// object means the operator pruned the fields and they should stop being set;
	// a live object that carries them means they are honored and are kept.
	topLevelSupported := true
	if liveSpec != nil {
		if liveSpec.GroupID == "" {
			// first encounter: try setting the fields once; if a later reconcile
			// still sees an empty GroupID, the operator pruned them
			topLevelSupported = !connectFieldsAppliedOnce.Swap(true)
		} else {
			connectFieldsAppliedOnce.Store(true)
		}
	}

	username := s.getConnectClusterUserName()

	k.Spec = &strimzi.KafkaConnectSpec{
		Replicas:           &replicas,
		BootstrapServers:   s.getBootstrapServersString(),
		Version:            &version,
		Config:             &config,
		GroupID:            topics.GroupID,
		ConfigStorageTopic: topics.ConfigStorageTopic,
		OffsetStorageTopic: topics.OffsetStorageTopic,
		StatusStorageTopic: topics.StatusStorageTopic,
		Image:              &image,
		Resources: &strimzi.KafkaConnectSpecResources{
			Requests: &kcRequests,
			Limits:   &kcLimits,
		},
		Template: &strimzi.KafkaConnectSpecTemplate{
			Pod: &strimzi.KafkaConnectSpecTemplatePod{
				ImagePullSecrets: []strimzi.KafkaConnectSpecTemplatePodImagePullSecretsElem{},
			},
		},
		JvmOptions: &strimzi.KafkaConnectSpecJvmOptions{
			Xms: utils.StringPtr("2G"),
			Xmx: utils.StringPtr("2G"),
		},
	}

	if !topLevelSupported {
		k.Spec.GroupID = ""
		k.Spec.ConfigStorageTopic = ""
		k.Spec.OffsetStorageTopic = ""
		k.Spec.StatusStorageTopic = ""
	}

	secName, err := s.getKafkaConnectTrustedCertSecretName()
	if err != nil {
		return err
	}

	if !s.GetEnv().Spec.Providers.Kafka.EnableLegacyStrimzi {
		k.Spec.Tls = &strimzi.KafkaConnectSpecTls{
			TrustedCertificates: []strimzi.KafkaConnectSpecTlsTrustedCertificatesElem{{
				Certificate: "ca.crt",
				SecretName:  secName,
			}},
		}
		k.Spec.Authentication = &strimzi.KafkaConnectSpecAuthentication{
			PasswordSecret: &strimzi.KafkaConnectSpecAuthenticationPasswordSecret{
				Password:   "password",
				SecretName: username,
			},
			Type:     "scram-sha-512",
			Username: &username,
		}
	}

	// configures this KafkaConnect to use KafkaConnector resources to avoid needing to call the
	// Connect REST API directly
	annotations := k.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["strimzi.io/use-connector-resources"] = "true"
	k.SetAnnotations(annotations)
	k.SetOwnerReferences([]metav1.OwnerReference{s.GetEnv().MakeOwnerReference()})
	k.SetName(getConnectClusterName(s.GetEnv()))
	k.SetNamespace(getConnectNamespace(s.GetEnv()))
	k.SetLabels(providers.Labels{"env": s.GetEnv().Name})

	// add pull secrets to the kafka cluster pod template configurations
	secretNames, err := pullsecrets.CopyPullSecrets(s.GetProvider(), getConnectNamespace(s.GetEnv()), s.GetEnv())

	if err != nil {
		return err
	}

	for _, name := range secretNames {
		k.Spec.Template.Pod.ImagePullSecrets = append(k.Spec.Template.Pod.ImagePullSecrets, strimzi.KafkaConnectSpecTemplatePodImagePullSecretsElem{Name: &name})
	}

	return s.GetCache().Update(KafkaConnect, k)
}

func getSecretRef(s providers.RootProvider) (types.NamespacedName, error) {
	secretRef := types.NamespacedName{
		Name:      s.GetEnv().Spec.Providers.Kafka.ManagedSecretRef.Name,
		Namespace: s.GetEnv().Spec.Providers.Kafka.ManagedSecretRef.Namespace,
	}
	nullName := types.NamespacedName{}
	if secretRef == nullName {
		return nullName, errors.NewClowderError("no secret ref defined for managed Kafka")
	}
	return secretRef, nil
}

func getSecret(s providers.RootProvider) (*core.Secret, error) {
	secretRef, err := getSecretRef(s)
	if err != nil {
		return nil, err
	}

	secret := &core.Secret{}

	if err = s.GetClient().Get(s.GetCtx(), secretRef, secret); err != nil {
		return nil, err
	}

	return secret, nil
}

func getBrokerConfig(secret *core.Secret) ([]config.BrokerConfig, error) {
	brokers := []config.BrokerConfig{}

	port, password, username, hostname, hostnames, cacert, saslMechanism, err := destructureSecret(secret)
	if err != nil {
		return brokers, err
	}

	if len(hostnames) == 0 {
		// if there is no 'hostnames' key found, fall back to using 'hostname' key
		hostnames = append(hostnames, hostname)
	}

	saslType := config.BrokerConfigAuthtypeSasl

	for _, hostname := range hostnames {
		broker := config.BrokerConfig{}
		broker.Hostname = hostname
		broker.Port = &port
		broker.Authtype = &saslType
		if cacert != "" {
			broker.Cacert = &cacert
		}
		broker.Sasl = &config.KafkaSASLConfig{
			Password:         &password,
			Username:         &username,
			SecurityProtocol: utils.StringPtr("SASL_SSL"),
			SaslMechanism:    utils.StringPtr(saslMechanism),
		}
		broker.SecurityProtocol = utils.StringPtr("SASL_SSL")
		brokers = append(brokers, broker)
	}

	return brokers, nil
}

func destructureSecret(secret *core.Secret) (int, string, string, string, []string, string, string, error) {
	port, err := strconv.Atoi(string(secret.Data["port"]))
	if err != nil {
		return 0, "", "", "", []string{}, "", "", err
	}
	password := string(secret.Data["password"])
	username := string(secret.Data["username"])
	hostname := string(secret.Data["hostname"])
	cacert := ""
	if val, ok := secret.Data["cacert"]; ok {
		cacert = string(val)
	}
	saslMechanism := "PLAIN"
	if val, ok := secret.Data["saslMechanism"]; ok {
		saslMechanism = string(val)
	}

	hostnames := []string{}
	if val, ok := secret.Data["hostnames"]; ok {
		// 'hostnames' key is expected to be a comma,separated,list of broker hostnames
		hostnames = strings.Split(string(val), ",")
	}
	return int(port), password, username, hostname, hostnames, cacert, saslMechanism, nil
}
