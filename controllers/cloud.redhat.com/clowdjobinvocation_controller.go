/*


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	rc "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"

	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/errors"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/iqe"
	jobProvider "github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/job"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/RedHatInsights/rhc-osdk-utils/utils"
)

// ExpectedImageTagAnnotation is the annotation key used on ClowdJobInvocations
// to specify the expected image tag that the ClowdApp must have before the job runs.
const ExpectedImageTagAnnotation = "clowder.redhat.com/expected-image-tag"

// JobSpecHashAnnotation holds the expected hash before the first invocation
// and the last applied hash once the CJI has invoked its Jobs.
const JobSpecHashAnnotation = "clowder.redhat.com/job-spec-hash"

// jobSpecHash returns a short hash of the relevant Job fields that should
// trigger a re-run when they change. We hash PodSpec (Image, Env, Command, Args,
// Resources, Volumes) plus Job-level fields like ActiveDeadlineSeconds, Parallelism, Completions.
func jobSpecHash(job *crd.Job) (string, error) {
	hashData := struct {
		PodSpec               crd.PodSpec `json:"podSpec"`
		ActiveDeadlineSeconds *int64      `json:"activeDeadlineSeconds,omitempty"`
		Parallelism           *int32      `json:"parallelism,omitempty"`
		Completions           *int32      `json:"completions,omitempty"`
		RestartPolicy         string      `json:"restartPolicy,omitempty"`
	}{
		PodSpec:               job.PodSpec,
		ActiveDeadlineSeconds: job.ActiveDeadlineSeconds,
		Parallelism:           job.Parallelism,
		Completions:           job.Completions,
		RestartPolicy:         string(job.RestartPolicy),
	}
	b, err := json.Marshal(hashData)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])[:16], nil
}

// computeCJIJobHash computes a combined hash for all jobs referenced by the CJI.
// It fetches each job by name from the ClowdApp and hashes them, sorting for determinism.
func computeCJIJobHash(app *crd.ClowdApp, cji *crd.ClowdJobInvocation) (string, error) {
	var hashes []string
	for _, jobName := range cji.Spec.Jobs {
		job, err := getJobFromName(jobName, app)
		if err != nil {
			return "", err
		}
		h, err := jobSpecHash(&job)
		if err != nil {
			return "", err
		}
		hashes = append(hashes, jobName+":"+h)
	}
	sort.Strings(hashes)
	combined := strings.Join(hashes, "|")
	h := sha256.Sum256([]byte(combined))
	return hex.EncodeToString(h[:])[:16], nil
}

// ClowdJobInvocationReconciler reconciles a ClowdJobInvocation object
type ClowdJobInvocationReconciler struct {
	client.Client
	APIReader client.Reader
	Log       logr.Logger
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder
}

// +kubebuilder:rbac:groups=cloud.redhat.com,resources=clowdjobinvocations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=cloud.redhat.com,resources=clowdjobinvocations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cloud.redhat.com,resources=clowdapps,verbs=get;list;watch
// +kubebuilder:rbac:groups=cloud.redhat.com,resources=clowdapps/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=configmaps;services;persistentvolumeclaims;secrets;events;namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=cronjobs;jobs,verbs=get;list;create;update;watch;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch

// Reconcile CJI Resources
func (r *ClowdJobInvocationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	qualifiedName := fmt.Sprintf("%s:%s", req.Namespace, req.Name)
	log := r.Log.WithValues("jobinvocation", qualifiedName)
	ctx = context.WithValue(ctx, errors.ClowdKey("log"), &log)
	ctx = context.WithValue(ctx, errors.ClowdKey("recorder"), &r.Recorder)

	cji := crd.ClowdJobInvocation{}
	if err := r.Get(ctx, req.NamespacedName, &cji); err != nil {
		if k8serr.IsNotFound(err) {
			// Must have been deleted
			return ctrl.Result{}, nil
		}
		r.Log.Error(err, "CJI not found")
		return ctrl.Result{}, err
	}

	cacheConfig := rc.NewCacheConfig(Scheme, nil, ProtectedGVKs, rc.Options{StrictGVK: true, DebugOptions: DebugOptions, Ordering: applyOrder})
	cache := rc.NewObjectCache(ctx, r.Client, &log, cacheConfig)
	cache.AddPossibleGVKFromIdent(
		iqe.IqeSecret,
		iqe.VaultSecret,
		iqe.ClowdJob,
		iqe.IqeClowdJob,
	)

	// Deprecated, used to handle any lagging CJIs that would otherwise throw errors
	if cji.Status.Jobs != nil {

		// Warn, and set the CJI not to reconcile again. If you can see "jobs", the cji has been invoked previously
		r.Log.Info("jobinvocation", cji.Name, "Warning: deprecated CJI status; please remove this CJI and reinvoke to reset the Completed status")
		cji.Status.JobMap = map[string]crd.JobConditionState{}
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationSuccessful, nil); condErr != nil {
			return ctrl.Result{}, condErr
		}
		return ctrl.Result{}, nil
	}

	invoked := cji.Status.Completed || len(cji.Status.JobMap) > 0
	storedHash := cji.Annotations[JobSpecHashAnnotation]
	// Never replay a legacy invocation on upgrade. Its original spec is unknown.
	if invoked && (storedHash == "" || cji.Spec.Disabled || len(cji.Spec.Jobs) == 0) {
		return ctrl.Result{}, SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationSuccessful, nil)
	}

	if cji.Spec.Disabled {
		r.Log.Info("ClowdJobInvocation is disabled, skipping job invocation",
			"ClowdJobInvocation", fmt.Sprintf("%s:%s", cji.Namespace, cji.Name))
		if cji.Status.JobMap == nil {
			cji.Status.JobMap = map[string]crd.JobConditionState{}
		}
		r.Recorder.Eventf(&cji, "Normal", "ClowdJobInvocationDisabled",
			"ClowdJobInvocation [%s] is disabled; no jobs will run", cji.Name)
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationSuccessful, nil); condErr != nil {
			return ctrl.Result{}, condErr
		}
		return ctrl.Result{}, nil
	}

	r.Log.Info("Reconciliation started", "ClowdJobInvocation", fmt.Sprintf("%s:%s", cji.Namespace, cji.Name))
	ctx = context.WithValue(ctx, errors.ClowdKey("obj"), &cji)

	// Get the ClowdApp directly from the API server, bypassing the informer
	// cache. When a ClowdApp update and CJI creation are applied together,
	// the cache may still serve the old ClowdApp spec, causing the job to
	// use a stale image or env vars.
	app := crd.ClowdApp{}
	appErr := r.APIReader.Get(ctx, types.NamespacedName{
		Name:      cji.Spec.AppName,
		Namespace: req.Namespace,
	}, &app)

	if !invoked {
		cji.Status.JobMap = map[string]crd.JobConditionState{}
	}

	// Determine if the ClowdApp containing the Job exists
	if appErr != nil {
		r.Recorder.Eventf(&cji, "Warning", "ClowdAppMissing", "ClowdApp [%s] is missing; Job cannot be invoked", cji.Spec.AppName)
		r.Log.Error(appErr, "App not found", "ClowdApp", cji.Spec.AppName, "namespace", cji.Namespace)
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, appErr); condErr != nil {
			return ctrl.Result{}, condErr
		}
		// requeue with a buffer to let the app come up
		return ctrl.Result{Requeue: true}, appErr
	}

	// Compare and render from the same API read. Keep tracking the previous
	// Jobs until the replacement spec is ready to run.
	currentHash, hashErr := computeCJIJobHash(&app, &cji)
	if invoked {
		tag := cji.Annotations[ExpectedImageTagAnnotation]
		if hashErr != nil || currentHash == storedHash || (tag != "" && !appJobImagesContainTag(&app, cji.Spec.Jobs, tag)) {
			return ctrl.Result{}, SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationSuccessful, nil)
		}
	}

	// Ensure the ClowdApp has been reconciled with its current spec before
	// creating jobs. Without this check, a CJI created concurrently with a
	// ClowdApp update may read a stale job spec (old image or env like POD_CONFIG)
	// from the informer cache before the ClowdApp controller has reconciled.
	// We now always check Generation, including when Status.Generation==0, to avoid
	// racing on first reconcile or on env-only changes (e.g. DATABASE_ADMIN_CONFIG
	// / schema_migration=172). The previous skip for Status.Generation==0 was for
	// backward compatibility with very old apps that never had generation tracking;
	// those apps will now requeue once and then proceed after first status update.
	if app.Generation != app.Status.Generation {
		r.Log.Info("App not yet reconciled with current generation, requeue",
			"jobinvocation", cji.Spec.AppName,
			"namespace", app.Namespace,
			"appGeneration", app.Generation,
			"statusGeneration", app.Status.Generation,
		)
		reconcileErr := errors.NewClowderError(fmt.Sprintf(
			"ClowdApp [%s] has not been reconciled with the current generation (spec: %d, status: %d)",
			cji.Spec.AppName, app.Generation, app.Status.Generation,
		))
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, reconcileErr); condErr != nil {
			return ctrl.Result{}, condErr
		}
		return ctrl.Result{Requeue: true}, reconcileErr
	}

	// If the CJI carries an expected-image-tag annotation, verify the
	// ClowdApp's job images contain that tag before proceeding. This
	// handles the case where the CJI is applied before the ClowdApp has
	// been updated with the new image by the deployment pipeline.
	if expectedTag, ok := cji.Annotations[ExpectedImageTagAnnotation]; ok && expectedTag != "" {
		if !appJobImagesContainTag(&app, cji.Spec.Jobs, expectedTag) {
			r.Log.Info("ClowdApp job images do not yet contain expected tag, requeue",
				"jobinvocation", cji.Name,
				"expectedTag", expectedTag,
				"appName", cji.Spec.AppName,
			)
			r.Recorder.Eventf(&cji, "Warning", "ImageTagMismatch",
				"ClowdApp [%s] does not yet have expected image tag [%s]; requeueing",
				cji.Spec.AppName, expectedTag)
			imageErr := errors.NewClowderError(fmt.Sprintf(
				"ClowdApp [%s] job images do not contain expected tag [%s]",
				cji.Spec.AppName, expectedTag,
			))
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, imageErr); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{Requeue: true}, imageErr
		}
	}

	// A caller-supplied hash gates the first invocation only. On subsequent
	// runs the stored hash describes the previous Jobs, not the desired spec.
	if !invoked && storedHash != "" && hashErr == nil && currentHash != storedHash {
		r.Recorder.Eventf(&cji, "Warning", "JobSpecHashMismatch",
			"ClowdApp [%s] job spec hash mismatch (expected %s, got %s); requeueing",
			cji.Spec.AppName, storedHash, currentHash)
		err := errors.NewClowderError(fmt.Sprintf(
			"ClowdApp [%s] job spec hash mismatch (expected %s, got %s)",
			cji.Spec.AppName, storedHash, currentHash))
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
			return ctrl.Result{}, condErr
		}
		return ctrl.Result{}, err
	}

	// Determine if the ClowdApp containing the Job is ready
	notReadyError := r.HandleNotReady(ctx, app, cji)
	if notReadyError != nil {
		return ctrl.Result{Requeue: true}, notReadyError
	}

	// Get the ClowdEnv for InvokeJob. Env is needed to build out our pod
	// template for each job
	env := crd.ClowdEnvironment{}
	envErr := r.Get(ctx, types.NamespacedName{
		Name: app.Spec.EnvName,
	}, &env)

	if envErr != nil {
		r.Recorder.Eventf(&cji, "Warning", "ClowdEnvMissing", "ClowdEnv [%s] is missing; Job cannot be invoked", app.Spec.EnvName)
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, envErr); condErr != nil {
			return ctrl.Result{}, condErr
		}
		// requeue with a buffer to let the env come up
		return ctrl.Result{Requeue: true}, envErr
	}

	// Build replacements separately so a failed render or apply leaves the
	// previous invocation intact.
	next := cji.DeepCopy()
	if hashErr == nil && len(cji.Spec.Jobs) > 0 {
		if next.Annotations == nil {
			next.Annotations = map[string]string{}
		}
		next.Annotations[JobSpecHashAnnotation] = currentHash
	}
	next.Status.JobMap = map[string]crd.JobConditionState{}

	// Walk the job names to be invoked and match in the ClowdApp Spec
	for _, jobName := range cji.Spec.Jobs {
		// Match the crd.Job name to the JobTemplate in ClowdApp
		job, err := getJobFromName(jobName, &app)
		if err != nil {
			r.Recorder.Eventf(&app, "Warning", "JobNameMissing", "ClowdApp [%s] has no job defined for that name", jobName)
			r.Log.Info("Error finding job", "jobinvocation", cji.Spec.AppName, "namespace", app.Namespace, "err", err)
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{}, err
		}
		job.Name = fmt.Sprintf("%s-%s", app.Name, jobName)

		// We have a match that isn't running and can invoke the job
		r.Log.Info("Invoking job", "jobinvocation", job.Name, "namespace", app.Namespace)

		if err := r.InvokeJob(&cache, &job, &app, &env, next); err != nil {
			r.Log.Error(err, "Job Invocation Failed", "jobinvocation", jobName, "namespace", app.Namespace)
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
				return ctrl.Result{}, condErr
			}
			r.Recorder.Eventf(&cji, "Warning", "JobNotInvoked", "Job [%s] could not be invoked", jobName)
			return ctrl.Result{Requeue: true}, err
		}
	}

	// Check IQE struct to see if we need to invoke an IQE Job
	// In the future, we'll need to handle other types, but this will suffice since testing only has iqe.
	var emptyTesting crd.IqeJobSpec
	if cji.Spec.Testing.Iqe != emptyTesting {

		nn := types.NamespacedName{
			Name:      cji.GenerateJobName(),
			Namespace: cji.Namespace,
		}

		j := batchv1.Job{}
		if err := cache.Create(iqe.IqeClowdJob, nn, &j); err != nil {
			r.Log.Error(err, "Iqe Job could not be created via cache", "jobinvocation", nn.Name)
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{}, err
		}

		if err := iqe.CreateIqeJobResource(ctx, &cache, next, &env, &app, nn, &j, r.Log, r.Client); err != nil {
			r.Log.Error(err, "Iqe Job creation encountered an error", "jobinvocation", nn.Name)
			r.Recorder.Eventf(&cji, "Warning", "IQEJobFailure", "Job [%s] failed to invoke", j.Name)
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{}, err
		}

		if err := cache.Update(iqe.IqeClowdJob, &j); err != nil {
			r.Log.Error(err, "Iqe Job could not update via cache", "jobinvocation", nn.Name)
			if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, err); condErr != nil {
				return ctrl.Result{}, condErr
			}
			return ctrl.Result{}, err

		}
		r.Log.Info("Iqe Job Invoked Successfully", "jobinvocation", nn.Name, "namespace", app.Namespace)
		next.Status.JobMap[nn.Name] = crd.JobInvoked

		r.Recorder.Eventf(&cji, "Normal", "IQEJobInvoked", "Job [%s] was invoked successfully", j.Name)
	}

	if cacheErr := cache.ApplyAll(); cacheErr != nil {
		if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, cacheErr); condErr != nil {
			return ctrl.Result{}, condErr
		}
		return ctrl.Result{}, cacheErr
	}

	if next.Annotations[JobSpecHashAnnotation] != storedHash {
		// Patch only the annotation. The API returns the previous status,
		// which we compare with the new JobMap below.
		before := cji.DeepCopy()
		cji.Annotations = next.Annotations
		if err := r.Patch(ctx, &cji, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
	}

	oldStatus := cji.Status.DeepCopy()
	cji.Status.JobMap = next.Status.JobMap
	return ctrl.Result{}, setClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationSuccessful, oldStatus, nil)
}

// InvokeJob is responsible for applying the Job. It also updates and reports
// the status of that job
func (r *ClowdJobInvocationReconciler) InvokeJob(cache *rc.ObjectCache, job *crd.Job, app *crd.ClowdApp, env *crd.ClowdEnvironment, cji *crd.ClowdJobInvocation) error {
	// Update job name to avoid collisions
	randomString := utils.RandStringLower(7)
	jobName := fmt.Sprintf("%s-%s", job.Name, randomString)

	nn := types.NamespacedName{
		Namespace: cji.Namespace,
	}

	labelMaxLength := 63

	if len(jobName) > labelMaxLength {
		return errors.NewClowderError(fmt.Sprintf("[%s] contains a label with character length greater than 63", jobName))
	}
	nn.Name = jobName

	j := batchv1.Job{}
	if err := cache.Create(iqe.ClowdJob, nn, &j); err != nil {
		return err
	}

	if err := jobProvider.CreateJobResource(cji, env, app, nn, job, &j); err != nil {
		return err
	}

	if err := cache.Update(iqe.ClowdJob, &j); err != nil {
		return err
	}

	r.Log.Info("Job Invoked Successfully", "jobinvocation", job.Name, "namespace", app.Namespace)
	if cji.Status.JobMap != nil {
		cji.Status.JobMap[j.Name] = crd.JobInvoked
	} else {
		cji.Status.JobMap = map[string]crd.JobConditionState{j.Name: crd.JobInvoked}
	}
	r.Recorder.Eventf(cji, "Normal", "ClowdJobInvoked", "Job [%s] was invoked successfully", j.Name)

	return nil
}

// getJobFromName matches a CJI job name to an App's job definition
func getJobFromName(jobName string, app *crd.ClowdApp) (job crd.Job, err error) {
	for _, j := range app.Spec.Jobs {
		if j.Name == jobName {
			if j.Disabled {
				return crd.Job{}, errors.NewClowderError(fmt.Sprintf("Job [%s] is disabled", jobName))
			}
			return j, nil
		}
	}
	return crd.Job{}, errors.NewClowderError(fmt.Sprintf("No such job %s", jobName))
}

// appJobImagesContainTag checks whether the ClowdApp's job images for the
// requested jobs contain the expected image tag suffix (e.g., ":a634e3a").
func appJobImagesContainTag(app *crd.ClowdApp, jobNames []string, expectedTag string) bool {
	suffix := ":" + expectedTag
	for _, jobName := range jobNames {
		for _, j := range app.Spec.Jobs {
			if j.Name == jobName {
				if !strings.HasSuffix(j.PodSpec.Image, suffix) {
					return false
				}
				break
			}
		}
	}
	return true
}

const cjiAppIndex = "spec.appName"

func (r *ClowdJobInvocationReconciler) invocationsForApp(ctx context.Context, obj client.Object) []reconcile.Request {
	var invocations crd.ClowdJobInvocationList
	if err := r.List(ctx, &invocations, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{cjiAppIndex: obj.GetName()}); err != nil {
		r.Log.Error(err, "Failed to list invocations for ClowdApp", "app", client.ObjectKeyFromObject(obj))
		return nil
	}
	var requests []reconcile.Request
	for i := range invocations.Items {
		cji := &invocations.Items[i]
		if !cji.Spec.Disabled && len(cji.Spec.Jobs) > 0 && cji.Annotations[JobSpecHashAnnotation] != "" {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cji)})
		}
	}
	return requests
}

// SetupWithManager registers the CJI with the main manager process
func (r *ClowdJobInvocationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &crd.ClowdJobInvocation{}, cjiAppIndex,
		func(obj client.Object) []string {
			return []string{obj.(*crd.ClowdJobInvocation).Spec.AppName}
		}); err != nil {
		return err
	}
	r.Recorder = mgr.GetEventRecorderFor("clowdjobinvocation")
	return ctrl.NewControllerManagedBy(mgr).
		For(&crd.ClowdJobInvocation{}).
		Owns(&batchv1.Job{}).
		Watches(&crd.ClowdApp{}, handler.EnqueueRequestsFromMapFunc(r.invocationsForApp),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Duration(500*time.Millisecond), time.Duration(60*time.Second)),
		}).
		Complete(r)
}

// UpdateInvokedJobStatus updates the status of invoked jobs in a ClowdJobInvocation
func UpdateInvokedJobStatus(jobs *batchv1.JobList, cji *crd.ClowdJobInvocation) error {

	for _, s := range jobs.Items {
		jobName := s.Name
		if _, ok := cji.Status.JobMap[jobName]; ok {
			for _, c := range s.Status.Conditions {
				condition := c.Type
				switch condition {
				case batchv1.JobComplete:
					cji.Status.JobMap[jobName] = crd.JobComplete
				case batchv1.JobFailed:
					cji.Status.JobMap[jobName] = crd.JobFailed
				default:
					curr := cji.Status.JobMap[jobName]
					if curr != crd.JobComplete && curr != crd.JobFailed {
						cji.Status.JobMap[jobName] = crd.JobInvoked
					}
				}
			}
		}
	}
	return nil
}

// GetJobsStatus returns true if all jobs in the ClowdJobInvocation have completed successfully
func GetJobsStatus(jobs *batchv1.JobList, cji *crd.ClowdJobInvocation) bool {
	if cji.Spec.Disabled {
		return true
	}

	jobsRequired := len(cji.Spec.Jobs)
	var emptyTesting crd.IqeJobSpec
	if cji.Spec.Testing.Iqe != emptyTesting {
		jobsRequired++
	}
	jobsCompleted := countCompletedJobs(jobs, cji)
	return jobsCompleted == jobsRequired
}

func countCompletedJobs(jobs *batchv1.JobList, cji *crd.ClowdJobInvocation) int {

	jobsCompleted := 0

	// A job either completes successfully, or fails to succeed within the
	// backoffLimit threshold. The Condition status is only populated when
	// the jobs have succeeded or passed the backoff limit
	for _, s := range jobs.Items {
		jobName := s.Name
		if _, ok := cji.Status.JobMap[jobName]; ok {
			for _, c := range s.Status.Conditions {
				condition := c.Type
				if condition == batchv1.JobComplete || condition == batchv1.JobFailed {
					jobsCompleted++
				}
			}
		}
	}
	return jobsCompleted
}

// HandleNotReady checks if the ClowdApp is ready and if not, requeues for reconiliation
func (r *ClowdJobInvocationReconciler) HandleNotReady(ctx context.Context, app crd.ClowdApp, cji crd.ClowdJobInvocation) error {
	if app.IsReady() {
		return nil
	}
	if cji.Spec.RunOnNotReady {
		return nil
	}
	r.Recorder.Eventf(&app, "Warning", "ClowdAppNotReady", "ClowdApp [%s] is not ready", cji.Spec.AppName)
	r.Log.Info("App not yet ready, requeue", "jobinvocation", cji.Spec.AppName, "namespace", app.Namespace)
	readyErr := errors.NewClowderError(fmt.Sprintf("The %s app must be ready for CJI to start", cji.Spec.AppName))
	if condErr := SetClowdJobInvocationConditions(ctx, r.Client, &cji, crd.ReconciliationFailed, readyErr); condErr != nil {
		return condErr
	}

	// requeue with a buffer to let the app come up
	return readyErr
}
