package controllers

import (
	"context"
	"errors"
	"testing"
	"time"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type runFixture struct {
	*testing.T
	client.Client
	app *crd.ClowdApp
}

func newRunFixture(t *testing.T, hooks interceptor.Funcs) *runFixture {
	app := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns", UID: "app-id", Generation: 1},
		Spec: crd.ClowdAppSpec{EnvName: "env", Jobs: []crd.Job{
			{Name: "sql", PodSpec: crd.PodSpec{Image: "busybox:1", Env: []corev1.EnvVar{{Name: "SQL_JOB_FILE", Value: "a.sql"}}}},
			{Name: "other", PodSpec: crd.PodSpec{Image: "busybox:1"}},
		}},
		Status: crd.ClowdAppStatus{Generation: 1},
	}
	env := &crd.ClowdEnvironment{ObjectMeta: metav1.ObjectMeta{Name: app.Spec.EnvName}}
	c := fake.NewClientBuilder().WithScheme(Scheme).WithObjects(app, env).
		WithStatusSubresource(app, &crd.ClowdJobInvocation{}).WithInterceptorFuncs(hooks).Build()
	return &runFixture{t, c, app}
}

func (f *runFixture) create(name string, jobs ...string) *crd.ClowdJobInvocation {
	f.Helper()
	cji := &crd.ClowdJobInvocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID(name), Annotations: map[string]string{ExpectedImageTagAnnotation: "1"}},
		Spec: crd.ClowdJobInvocationSpec{AppName: f.app.Name, RunOnNotReady: true, Jobs: jobs}}
	require.NoError(f.T, f.Create(f.Context(), cji))
	return cji
}

// Age the request past the fallback interval before its first reconcile.
func (f *runFixture) paired(name string, jobs ...string) *crd.ClowdJobInvocation {
	f.Helper()
	cji := f.create(name, jobs...)
	cji.Annotations[invocationAnnotation] = name
	cji.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Minute))
	require.NoError(f.T, f.Update(f.Context(), cji))
	return cji
}

func (f *runFixture) reconcile(cji *crd.ClowdJobInvocation) error {
	f.Helper()
	// Rebuild the reconciler each time to exercise recovery without local state.
	r := &ClowdJobInvocationReconciler{Client: f.Client, APIReader: f.Client, Scheme: Scheme, Recorder: record.NewFakeRecorder(50)}
	key := client.ObjectKeyFromObject(cji)
	_, err := r.Reconcile(f.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(f.T, f.Get(f.Context(), key, cji))
	return err
}

func (f *runFixture) updateApp(file, target string) {
	f.Helper()
	pod := &f.app.Spec.Jobs[0].PodSpec
	pod.Env[0].Value = file
	if target != "" {
		pod.Metadata.Annotations = map[string]string{invocationAnnotation: target}
	}
	f.app.Generation++
	require.NoError(f.T, f.Update(f.Context(), f.app))
	f.app.Status.Generation = f.app.Generation
	require.NoError(f.T, f.Status().Update(f.Context(), f.app))
}

func (f *runFixture) jobs(count int) []batchv1.Job {
	f.Helper()
	var jobs batchv1.JobList
	require.NoError(f.T, f.List(f.Context(), &jobs))
	require.Equal(f.T, count, len(jobs.Items))
	return jobs.Items
}

func (f *runFixture) finish(j batchv1.Job) {
	f.Helper()
	j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(f.T, f.Status().Update(f.Context(), &j))
}

func TestCJIUnpairedWindow(t *testing.T) {
	t.Run("CJI first", func(t *testing.T) {
		f := newRunFixture(t, interceptor.Funcs{})
		next := f.create("next", "sql")
		next.CreationTimestamp = metav1.NewTime(time.Now().Add(-6 * time.Second))
		require.NoError(t, f.Update(f.Context(), next))
		require.NoError(t, f.reconcile(next))
		f.jobs(0)

		f.updateApp("b.sql", "")
		next.CreationTimestamp = metav1.NewTime(time.Now().Add(-11 * time.Second))
		require.NoError(t, f.Update(f.Context(), next))
		require.NoError(t, f.reconcile(next))
		job := f.jobs(1)[0]
		require.Equal(t, "b.sql", job.Spec.Template.Spec.Containers[0].Env[0].Value)
	})

	t.Run("app first", func(t *testing.T) {
		start := time.Unix(100, 0)
		run := jobRun{job: &batchv1.Job{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(start)}}}
		cji := &crd.ClowdJobInvocation{}
		cji.CreationTimestamp = metav1.NewTime(start.Add(10 * time.Second))
		require.True(t, sameBundle(&run, cji))
		cji.CreationTimestamp = metav1.NewTime(start.Add(11 * time.Second))
		require.False(t, sameBundle(&run, cji))
	})
}

func TestCJICombinedUpdate(t *testing.T) {
	for _, order := range []string{"app-first", "new-invocation-first", "paired-cji-first", "paired-app-first", "uid-only"} {
		t.Run(order, func(t *testing.T) {
			f := newRunFixture(t, interceptor.Funcs{})
			old := f.create("original", "sql")
			if order == "paired-cji-first" || order == "paired-app-first" {
				f.updateApp("a.sql", old.Name)
			}
			require.NoError(t, f.reconcile(old))
			initial := f.jobs(1)[0]
			f.finish(initial)
			require.NoError(t, f.reconcile(old))
			var next *crd.ClowdJobInvocation
			file := "b.sql"
			switch order {
			case "app-first":
				f.updateApp(file, "")
				require.NoError(t, f.reconcile(old))
				f.jobs(2)
				next = f.create("next", "sql")
			case "new-invocation-first":
				f.updateApp(file, "")
				next = f.create("next", "sql")
			case "paired-cji-first":
				next = f.paired("next", "sql")
				require.NoError(t, f.reconcile(next))
				f.jobs(1)
				f.updateApp(file, next.Name)
			case "paired-app-first":
				f.updateApp(file, "next")
				require.NoError(t, f.reconcile(old))
				f.jobs(1)
				next = f.paired("next", "sql")
			case "uid-only":
				file = "a.sql"
				next = f.create("next", "sql")
			}
			require.NoError(t, f.reconcile(next))
			require.NoError(t, f.reconcile(old))
			require.NoError(t, f.reconcile(next))
			require.Len(t, next.Status.JobMap, 1)
			require.Len(t, old.Status.JobMap, 1)
			require.Contains(t, old.Status.JobMap, initial.Name)
			for _, j := range f.jobs(2) {
				if j.Name == initial.Name {
					continue
				}
				require.True(t, belongsTo(&j, next))
				require.Contains(t, next.Status.JobMap, j.Name)
				require.Equal(t, file, j.Spec.Template.Spec.Containers[0].Env[0].Value)
			}
		})
	}
}

func TestCJIFirstPairedDeployment(t *testing.T) {
	f := newRunFixture(t, interceptor.Funcs{})
	old := f.create("old", "sql")
	require.NoError(t, f.reconcile(old))
	f.finish(f.jobs(1)[0])
	require.NoError(t, f.reconcile(old))

	// No marker exists yet on the app. A delayed app update must never
	// let the new invocation run the previous SQL file.
	next := f.paired("next", "sql")
	require.NoError(t, f.reconcile(next))
	require.NoError(t, f.reconcile(next))
	f.jobs(1)
	f.updateApp("b.sql", next.Name)
	require.NoError(t, f.reconcile(old))
	require.NoError(t, f.reconcile(next))
	require.NoError(t, f.reconcile(next))
	for _, j := range f.jobs(2) {
		if !jobFinished(&j) {
			require.True(t, belongsTo(&j, next))
			require.Equal(t, "b.sql", j.Spec.Template.Spec.Containers[0].Env[0].Value)
		}
	}
}

func TestCJIPairingRequiresEveryJob(t *testing.T) {
	f := newRunFixture(t, interceptor.Funcs{})
	next := f.paired("next", "sql", "other")
	f.updateApp("b.sql", next.Name)
	require.NoError(t, f.reconcile(next))
	f.jobs(0)

	f.app.Spec.Jobs[1].PodSpec.Metadata.Annotations = map[string]string{invocationAnnotation: next.Name}
	f.updateApp("b.sql", next.Name)
	require.NoError(t, f.reconcile(next))
	f.jobs(2)
}

func TestCJIManualRetryOfPairedJob(t *testing.T) {
	f := newRunFixture(t, interceptor.Funcs{})
	deployment := f.paired("deployment", "sql")
	f.updateApp("a.sql", deployment.Name)
	require.NoError(t, f.reconcile(deployment))
	initial := f.jobs(1)[0]

	retry := f.create("manual", "sql")
	require.NoError(t, f.reconcile(retry))
	require.NoError(t, f.reconcile(retry))
	for _, j := range f.jobs(2) {
		if j.Name != initial.Name {
			require.True(t, belongsTo(&j, retry))
			require.NotNil(t, j.Spec.Suspend)
			require.True(t, *j.Spec.Suspend)
		}
	}
	f.finish(initial)
	require.NoError(t, f.reconcile(retry))
	for _, j := range f.jobs(2) {
		if belongsTo(&j, retry) {
			require.False(t, j.Spec.Suspend != nil && *j.Spec.Suspend)
			f.finish(j)
		}
	}
	require.NoError(t, f.reconcile(retry))
	require.True(t, retry.Status.Completed)

	// A manual run must neither follow future changes nor prevent the
	// paired invocation from observing them.
	f.updateApp("b.sql", deployment.Name)
	require.NoError(t, f.reconcile(retry))
	f.jobs(2)
	require.NoError(t, f.reconcile(deployment))
	require.NoError(t, f.reconcile(retry))
	for _, j := range f.jobs(3) {
		if !jobFinished(&j) {
			require.True(t, belongsTo(&j, deployment))
			require.Equal(t, "b.sql", j.Spec.Template.Spec.Containers[0].Env[0].Value)
		}
	}
}

func TestCJIRecoverRun(t *testing.T) {
	for _, stage := range []string{"initial-patch", "initial-status", "replacement-patch", "replacement-status"} {
		t.Run(stage, func(t *testing.T) {
			injected := errors.New("write failed")
			fail := ""
			f := newRunFixture(t, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*crd.ClowdJobInvocation); ok && fail == "patch" {
						fail = ""
						return injected
					}
					return c.Patch(ctx, obj, p, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*crd.ClowdJobInvocation); ok && fail == "status" {
						fail = ""
						return injected
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			cji := f.create("one", "sql")
			count := 1
			if stage == "replacement-patch" || stage == "replacement-status" {
				require.NoError(t, f.reconcile(cji))
				f.finish(f.jobs(1)[0])
				require.NoError(t, f.reconcile(cji))
				f.updateApp("b.sql", "")
				count++
			}
			if stage == "initial-patch" || stage == "replacement-patch" {
				fail = "patch"
			} else {
				fail = "status"
			}
			require.ErrorIs(t, f.reconcile(cji), injected)
			f.jobs(count)
			require.NoError(t, f.reconcile(cji))
			require.False(t, cji.Status.Completed)
			require.Len(t, cji.Status.JobMap, 1)
			for _, j := range f.jobs(count) {
				if !jobFinished(&j) {
					require.Contains(t, cji.Status.JobMap, j.Name)
				}
			}
		})
	}
}

func TestCJIOnlyChangedEnvRuns(t *testing.T) {
	f := newRunFixture(t, interceptor.Funcs{})
	cji := f.create("both", "sql", "other")
	require.NoError(t, f.reconcile(cji))
	for _, j := range f.jobs(2) {
		f.finish(j)
	}
	require.NoError(t, f.reconcile(cji))
	f.app.Spec.Jobs[0].PodSpec.Args = []string{"new-arg"}
	f.updateApp("a.sql", "")
	require.NoError(t, f.reconcile(cji))
	f.jobs(2)
	f.app.Spec.Jobs[0].PodSpec.InitContainers = []crd.InitContainer{{Env: []corev1.EnvVar{{Name: "MODE", Value: "init"}}}}
	f.updateApp("a.sql", "")
	require.NoError(t, f.reconcile(cji))
	require.Len(t, cji.Status.JobMap, 2)
	for _, j := range f.jobs(3) {
		if j.Labels["job"] == "app-other" {
			require.Equal(t, crd.JobComplete, cji.Status.JobMap[j.Name])
		}
		if !jobFinished(&j) {
			require.Equal(t, "app-sql", j.Labels["job"])
		}
	}
}

func TestCJIUpgradeFrom1841(t *testing.T) {
	f := newRunFixture(t, interceptor.Funcs{})
	cji := f.create("old", "sql")
	hash, err := computeCJIJobHash(f.app, cji)
	require.NoError(t, err)
	previous := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ns", Name: "app-sql-legacy", Labels: map[string]string{"job": "app-sql"},
		OwnerReferences: []metav1.OwnerReference{cji.MakeOwnerReference()},
		Annotations:     map[string]string{JobSpecHashAnnotation: hash},
	}}
	require.NoError(t, f.Create(t.Context(), previous))
	f.finish(*previous)
	cji.Status.JobMap = map[string]crd.JobConditionState{previous.Name: crd.JobComplete}
	cji.Status.Completed = true
	require.NoError(t, f.Status().Update(t.Context(), cji))
	require.NoError(t, f.reconcile(cji))
	require.Equal(t, hash, cji.Annotations[JobSpecHashAnnotation])
	require.NoError(t, f.reconcile(cji))
	f.jobs(1)
	f.updateApp("b.sql", "")
	require.NoError(t, f.reconcile(cji))
	f.jobs(2)
	require.NotContains(t, cji.Status.JobMap, previous.Name)
}
