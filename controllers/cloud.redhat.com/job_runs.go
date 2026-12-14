package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"
	"github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/iqe"
	jobProvider "github.com/RedHatInsights/clowder/controllers/cloud.redhat.com/providers/job"
	rc "github.com/RedHatInsights/rhc-osdk-utils/resourceCache"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Keep the run identity on the Job itself. A successful create can outlive a
// failed CJI annotation or status write, including across a manager restart.
const jobRunAnnotation = "clowder.redhat.com/job-run"

type jobRun struct {
	AppUID     types.UID `json:"appUID"`
	Generation int64     `json:"generation"`
	Number     int64     `json:"number"`
	EnvHash    string    `json:"envHash"`
	Automatic  bool      `json:"automatic,omitempty"`
	job        *batchv1.Job
}

func jobEnvHash(pod crd.PodSpec) (string, error) {
	type initEnv struct {
		Name    string
		Inherit bool
		Env     []corev1.EnvVar
	}
	var init []initEnv
	for _, container := range pod.InitContainers {
		if len(container.Env) != 0 || container.InheritEnv {
			init = append(init, initEnv{container.Name, container.InheritEnv, container.Env})
		}
	}
	data, err := json.Marshal(struct {
		Env  []corev1.EnvVar
		Init []initEnv
	}{pod.Env, init})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), nil
}

func jobFinished(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

// #1841 recorded the combined hash on the Job but could leave the CJI
// without it. Establish a baseline only when that hash proves that today's
// spec is the one that ran. Never start a Job just because Clowder upgraded.
func (r *ClowdJobInvocationReconciler) seedJobRuns(ctx context.Context, cji *crd.ClowdJobInvocation) error {
	if len(cji.Status.JobMap) == 0 {
		return nil
	}
	var app crd.ClowdApp
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: cji.Namespace, Name: cji.Spec.AppName}, &app); err != nil {
		return client.IgnoreNotFound(err)
	}
	hash, err := computeCJIJobHash(&app, cji)
	if err != nil {
		return nil
	}
	for name := range cji.Status.JobMap {
		var job batchv1.Job
		if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: cji.Namespace, Name: name}, &job); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			continue
		}
		if !belongsTo(&job, cji) || job.Annotations[JobSpecHashAnnotation] != hash {
			continue
		}
		for _, requested := range cji.Spec.Jobs {
			if job.Labels["job"] != app.Name+"-"+requested {
				continue
			}
			spec, err := getJobFromName(requested, &app)
			if err != nil {
				return err
			}
			envHash, err := jobEnvHash(spec.PodSpec)
			if err != nil {
				return err
			}
			if job.Annotations[jobRunAnnotation] == "" {
				before := job.DeepCopy()
				data, err := json.Marshal(jobRun{AppUID: app.UID, Generation: app.Generation, EnvHash: envHash})
				if err != nil {
					return err
				}
				job.Annotations[jobRunAnnotation] = string(data)
				if err := r.Patch(ctx, &job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
					return err
				}
			}
			if cji.Annotations == nil {
				cji.Annotations = map[string]string{}
			}
			cji.Annotations[JobSpecHashAnnotation] = hash
		}
	}
	return nil
}

// Read through the API server, since the previous reconcile may have
// created a Job that has not yet arrived in the manager's cache.
func (r *ClowdJobInvocationReconciler) jobRuns(ctx context.Context, app *crd.ClowdApp, name string) ([]jobRun, error) {
	var jobs batchv1.JobList
	if err := r.APIReader.List(ctx, &jobs, client.InNamespace(app.Namespace), client.MatchingLabels{"job": name}); err != nil {
		return nil, err
	}
	var runs []jobRun
	for i := range jobs.Items {
		job := &jobs.Items[i]
		raw := job.Annotations[jobRunAnnotation]
		if raw == "" {
			continue
		}
		var run jobRun
		if err := json.Unmarshal([]byte(raw), &run); err != nil {
			return nil, fmt.Errorf("invalid run on Job %s: %w", job.Name, err)
		}
		owner := metav1.GetControllerOf(job)
		if run.AppUID != app.UID || run.Number < 0 || (run.Number > 0 && job.Name != runName(name, app, run.Number)) ||
			owner == nil || (owner.Kind != "" && owner.Kind != "ClowdJobInvocation") {
			continue
		}
		run.job = job
		runs = append(runs, run)
	}
	sort.Slice(runs, func(i, j int) bool {
		if runs[i].Number != runs[j].Number {
			return runs[i].Number < runs[j].Number
		}
		a, b := runs[i].job, runs[j].job
		if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.Name < b.Name
		}
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	})
	return runs, nil
}

// Only one Job for a given app and job name may run at a time. A suspended
// Job preserves the exact environment observed while an older run was active.
func (r *ClowdJobInvocationReconciler) advanceRuns(ctx context.Context, runs []jobRun) (bool, error) {
	for _, run := range runs {
		if jobFinished(run.job) {
			continue
		}
		if run.job.Spec.Suspend != nil && *run.job.Spec.Suspend {
			before := run.job.DeepCopy()
			run.job.Spec.Suspend = new(false)
			if err := r.Patch(ctx, run.job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	return false, nil
}

// The name is scoped to the next slot for this logical Job. Concurrent
// reconciles that see the same history must compete for the same create.
func runName(name string, app *crd.ClowdApp, number int64) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%d", app.Namespace, app.UID, name, number))
	return fmt.Sprintf("%.46s-%x", name, sum[:8])
}

func belongsTo(job *batchv1.Job, cji *crd.ClowdJobInvocation) bool {
	owner := metav1.GetControllerOf(job)
	return owner != nil && owner.Name == cji.Name && owner.UID == cji.UID
}

// If the app watch won the race against a new invocation in the same
// deployment, hand that pending automatic run to the explicit invocation.
func (r *ClowdJobInvocationReconciler) claimRun(ctx context.Context, run jobRun, cji *crd.ClowdJobInvocation) error {
	before := run.job.DeepCopy()
	run.Automatic = false
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}
	run.job.Annotations[jobRunAnnotation] = string(data)
	run.job.Labels["clowdjob"] = cji.Name
	for i, ref := range run.job.OwnerReferences {
		if ref.Controller != nil && *ref.Controller {
			run.job.OwnerReferences[i] = cji.MakeOwnerReference()
		}
	}
	return r.Patch(ctx, run.job, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// Mark both resources so the first paired CJI can recognize an older,
// unmarked app. An independent manual CJI has no such marker.
const invocationAnnotation = "clowder.redhat.com/invocation"

func invocationMatches(app *crd.ClowdApp, cji *crd.ClowdJobInvocation) (matched, explicit bool) {
	expected := cji.Annotations[invocationAnnotation]
	explicit = len(cji.Spec.Jobs) > 0
	for _, name := range cji.Spec.Jobs {
		job, err := getJobFromName(name, app)
		if err != nil {
			// An unpaired request follows normal missing/disabled Job handling.
			return expected == "", false
		}
		target := job.PodSpec.Metadata.Annotations[invocationAnnotation]
		if expected != "" && (expected != cji.Name || target != expected) {
			return false, true
		}
		if target == "" {
			explicit = false
		}
	}
	return true, explicit
}

// The two resources are separate API writes. Allow a short interval for an
// unpinned invocation to observe the app update in the same bundle. A paired
// invocation retries at this interval without falling back to an older spec.
const bundleInterval = 5 * time.Second

func sameBundle(run *jobRun, cji *crd.ClowdJobInvocation) bool {
	if run.job.CreationTimestamp.IsZero() || cji.CreationTimestamp.IsZero() {
		return !jobFinished(run.job)
	}
	return !cji.CreationTimestamp.After(run.job.CreationTimestamp.Add(bundleInterval))
}

func (r *ClowdJobInvocationReconciler) reconcileJob(ctx context.Context, cache *rc.ObjectCache, job *crd.Job, app *crd.ClowdApp, env *crd.ClowdEnvironment, cji *crd.ClowdJobInvocation, invoked bool) (bool, error) {
	runs, err := r.jobRuns(ctx, app, job.Name)
	if err != nil {
		return false, err
	}
	hash, err := jobEnvHash(job.PodSpec)
	if err != nil {
		return false, err
	}
	active, err := r.advanceRuns(ctx, runs)
	if err != nil {
		return false, err
	}

	var last, own *jobRun
	for i := range runs {
		last = &runs[i]
		// Drop obsolete mappings, including a run claimed by a newer CJI.
		delete(cji.Status.JobMap, last.job.Name)
		if belongsTo(last.job, cji) {
			own = last
		}
	}
	target := job.PodSpec.Metadata.Annotations[invocationAnnotation]
	switch {
	case own != nil:
		cji.Status.JobMap[own.job.Name] = crd.JobInvoked
		// A manual retry may be the latest run. Only the named deployment
		// follows env changes when the Job is paired.
		followsEnv := own == last
		if target != "" {
			followsEnv = target == cji.Name
		}
		if !followsEnv || own.EnvHash == hash || own.Generation > app.Generation {
			return own.job.Spec.Suspend != nil && *own.job.Spec.Suspend, nil
		}
	case invoked:
		// Never reconstruct a missing historical Job from today's spec.
		return false, nil
	case last != nil && last.Automatic && last.Generation == app.Generation && last.EnvHash == hash &&
		target == "" && sameBundle(last, cji):
		if err := r.claimRun(ctx, *last, cji); err != nil {
			return false, err
		}
		cji.Status.JobMap[last.job.Name] = crd.JobInvoked
		return last.job.Spec.Suspend != nil && *last.job.Spec.Suspend, nil
	}

	run := jobRun{AppUID: app.UID, Generation: app.Generation, Number: 1, EnvHash: hash, Automatic: own != nil}
	if last != nil {
		run.Number = last.Number + 1
	}
	nn := types.NamespacedName{Namespace: cji.Namespace, Name: runName(job.Name, app, run.Number)}
	j := batchv1.Job{}
	if err := cache.Create(iqe.ClowdJob, nn, &j); err != nil {
		return false, err
	}
	if j.ResourceVersion != "" {
		return false, fmt.Errorf("job %s already exists, refreshing run history", nn.Name)
	}
	if err := jobProvider.CreateJobResource(cji, env, app, nn, job, &j); err != nil {
		return false, err
	}
	data, err := json.Marshal(run)
	if err != nil {
		return false, err
	}
	j.Annotations[jobRunAnnotation] = string(data)
	if active {
		j.Spec.Suspend = new(true)
	}
	if err := cache.Update(iqe.ClowdJob, &j); err != nil {
		return false, err
	}
	if own != nil {
		delete(cji.Status.JobMap, own.job.Name)
	}
	cji.Status.JobMap[j.Name] = crd.JobInvoked
	r.Recorder.Eventf(cji, "Normal", "ClowdJobInvoked", "Job [%s] requested", j.Name)
	return active, nil
}
