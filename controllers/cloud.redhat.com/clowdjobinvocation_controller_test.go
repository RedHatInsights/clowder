package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	crd "github.com/RedHatInsights/clowder/apis/cloud.redhat.com/v1alpha1"
)

func TestCJIGenerationCheck(t *testing.T) {
	tests := []struct {
		name             string
		appGeneration    int64
		statusGeneration int64
		expectGenError   bool
	}{
		{
			name:             "generation matches - should pass generation check",
			appGeneration:    5,
			statusGeneration: 5,
			expectGenError:   false,
		},
		{
			name:             "generation mismatch with statusGeneration > 0 - should requeue",
			appGeneration:    6,
			statusGeneration: 5,
			expectGenError:   true,
		},
		{
			name:             "statusGeneration 0 - should requeue (no longer skip for backward compat, ensures env-only changes are caught)",
			appGeneration:    5,
			statusGeneration: 0,
			expectGenError:   true,
		},
		{
			name:             "large generation gap - should requeue",
			appGeneration:    100,
			statusGeneration: 95,
			expectGenError:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := "test-gen-check"

			cji := &crd.ClowdJobInvocation{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cji",
					Namespace: ns,
				},
				Spec: crd.ClowdJobInvocationSpec{
					AppName:       "test-app",
					RunOnNotReady: true,
					Jobs:          []string{"test-job"},
				},
			}

			app := &crd.ClowdApp{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-app",
					Namespace:  ns,
					Generation: tt.appGeneration,
				},
				Spec: crd.ClowdAppSpec{
					EnvName: "test-env",
					Jobs: []crd.Job{
						{
							Name: "test-job",
							PodSpec: crd.PodSpec{
								Image: "busybox:latest",
							},
						},
					},
				},
				Status: crd.ClowdAppStatus{
					Generation: tt.statusGeneration,
				},
			}

			cachedClient := fake.NewClientBuilder().
				WithScheme(Scheme).
				WithObjects(cji).
				WithStatusSubresource(&crd.ClowdJobInvocation{}).
				Build()

			apiReader := fake.NewClientBuilder().
				WithScheme(Scheme).
				WithObjects(app).
				Build()

			recorder := record.NewFakeRecorder(100)

			reconciler := &ClowdJobInvocationReconciler{
				Client:    cachedClient,
				APIReader: apiReader,
				Log:       ctrl.Log.WithName("test"),
				Scheme:    Scheme,
				Recorder:  recorder,
			}

			_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-cji",
					Namespace: ns,
				},
			})

			assert.Error(t, err)

			if tt.expectGenError {
				assert.Contains(t, err.Error(), "has not been reconciled with the current generation",
					"expected generation mismatch error, got: %s", err.Error())
			} else {
				assert.NotContains(t, err.Error(), "has not been reconciled with the current generation",
					"did not expect generation mismatch error, got: %s", err.Error())
			}
		})
	}
}

func TestCJIUsesAPIReaderNotCache(t *testing.T) {
	ns := "test-apireader"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cji",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:       "test-app",
			RunOnNotReady: true,
			Jobs:          []string{"test-job"},
		},
	}

	newApp := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-app",
			Namespace:  ns,
			Generation: 10,
		},
		Spec: crd.ClowdAppSpec{
			EnvName: "test-env",
			Jobs: []crd.Job{
				{
					Name: "test-job",
					PodSpec: crd.PodSpec{
						Image: "busybox:v2-new",
					},
				},
			},
		},
		Status: crd.ClowdAppStatus{
			Generation: 9,
		},
	}

	staleApp := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-app",
			Namespace:  ns,
			Generation: 9,
		},
		Spec: crd.ClowdAppSpec{
			EnvName: "test-env",
			Jobs: []crd.Job{
				{
					Name: "test-job",
					PodSpec: crd.PodSpec{
						Image: "busybox:v1-old",
					},
				},
			},
		},
		Status: crd.ClowdAppStatus{
			Generation: 9,
		},
	}

	// Cached client has the CJI and the STALE ClowdApp (simulates
	// informer cache lag). The controller must NOT use this.
	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji, staleApp).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	// APIReader has the NEW ClowdApp (simulates direct etcd read).
	// Generation 10 != status.generation 9, so the controller should
	// detect the mismatch and requeue rather than using the stale data.
	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(newApp).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cji",
			Namespace: ns,
		},
	})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "has not been reconciled with the current generation")
	assert.Contains(t, err.Error(), "spec: 10, status: 9")
}

func TestCJIAppNotFound(t *testing.T) {
	ns := "test-app-not-found"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cji",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:       "missing-app",
			RunOnNotReady: true,
			Jobs:          []string{"test-job"},
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cji",
			Namespace: ns,
		},
	})

	assert.Error(t, err)
	assert.NotContains(t, err.Error(), "has not been reconciled with the current generation")
}

func TestCJICompletedSkipsReconciliation(t *testing.T) {
	ns := "test-completed"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cji",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName: "test-app",
			Jobs:    []string{"test-job"},
		},
		Status: crd.ClowdJobInvocationStatus{
			Completed: true,
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cji",
			Namespace: ns,
		},
	})

	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestCJIExistingJobMapSkipsReconciliation(t *testing.T) {
	ns := "test-existing-jobmap"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cji",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName: "test-app",
			Jobs:    []string{"test-job"},
		},
		Status: crd.ClowdJobInvocationStatus{
			JobMap: map[string]crd.JobConditionState{
				"some-job": crd.JobInvoked,
			},
		},
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "some-job",
			Namespace: ns,
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji, job).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "test-cji",
			Namespace: ns,
		},
	})

	assert.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
}

func TestCJIExpectedImageTagMismatchRequeues(t *testing.T) {
	ns := "test-image-tag"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-db-migrations-newsha",
			Namespace: ns,
			Annotations: map[string]string{
				ExpectedImageTagAnnotation: "newsha",
			},
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:       "test-app",
			RunOnNotReady: true,
			Jobs:          []string{"run-db-migrations"},
		},
	}

	app := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-app",
			Namespace:  ns,
			Generation: 5,
		},
		Spec: crd.ClowdAppSpec{
			EnvName: "test-env",
			Jobs: []crd.Job{
				{
					Name: "run-db-migrations",
					PodSpec: crd.PodSpec{
						Image: "quay.io/myorg/myapp:oldsha",
					},
				},
			},
		},
		Status: crd.ClowdAppStatus{
			Generation: 5,
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(app).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "run-db-migrations-newsha",
			Namespace: ns,
		},
	})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "do not contain expected tag")
	assert.Contains(t, err.Error(), "newsha")
}

func TestCJIExpectedImageTagMatchProceeds(t *testing.T) {
	ns := "test-image-tag-match"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-db-migrations-newsha",
			Namespace: ns,
			Annotations: map[string]string{
				ExpectedImageTagAnnotation: "newsha",
			},
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:       "test-app",
			RunOnNotReady: true,
			Jobs:          []string{"run-db-migrations"},
		},
	}

	app := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-app",
			Namespace:  ns,
			Generation: 5,
		},
		Spec: crd.ClowdAppSpec{
			EnvName: "test-env",
			Jobs: []crd.Job{
				{
					Name: "run-db-migrations",
					PodSpec: crd.PodSpec{
						Image: "quay.io/myorg/myapp:newsha",
					},
				},
			},
		},
		Status: crd.ClowdAppStatus{
			Generation: 5,
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(app).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "run-db-migrations-newsha",
			Namespace: ns,
		},
	})

	// Should pass the image tag check and fail later (missing env, etc.)
	// but NOT with the "do not contain expected tag" error
	if err != nil {
		assert.NotContains(t, err.Error(), "do not contain expected tag")
	}
}

func TestCJINoAnnotationSkipsImageCheck(t *testing.T) {
	ns := "test-no-annotation"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "run-db-migrations-oldsha",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:       "test-app",
			RunOnNotReady: true,
			Jobs:          []string{"run-db-migrations"},
		},
	}

	app := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-app",
			Namespace:  ns,
			Generation: 5,
		},
		Spec: crd.ClowdAppSpec{
			EnvName: "test-env",
			Jobs: []crd.Job{
				{
					Name: "run-db-migrations",
					PodSpec: crd.PodSpec{
						Image: "quay.io/myorg/myapp:oldsha",
					},
				},
			},
		},
		Status: crd.ClowdAppStatus{
			Generation: 5,
		},
	}

	cachedClient := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	apiReader := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(app).
		Build()

	recorder := record.NewFakeRecorder(100)

	reconciler := &ClowdJobInvocationReconciler{
		Client:    cachedClient,
		APIReader: apiReader,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  recorder,
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "run-db-migrations-oldsha",
			Namespace: ns,
		},
	})

	// Should NOT hit the image tag check at all
	if err != nil {
		assert.NotContains(t, err.Error(), "do not contain expected tag")
	}
}

func TestCJIDisabledSkipsInvocation(t *testing.T) {
	ns := "test-cji-disabled"

	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "runner-cji-disabled",
			Namespace: ns,
		},
		Spec: crd.ClowdJobInvocationSpec{
			AppName:  "puptoo",
			Disabled: true,
			Jobs:     []string{"hello-cji"},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithObjects(cji).
		WithStatusSubresource(&crd.ClowdJobInvocation{}).
		Build()

	reconciler := &ClowdJobInvocationReconciler{
		Client:    client,
		APIReader: client,
		Log:       ctrl.Log.WithName("test"),
		Scheme:    Scheme,
		Recorder:  record.NewFakeRecorder(10),
	}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "runner-cji-disabled",
			Namespace: ns,
		},
	})
	assert.NoError(t, err)

	updated := &crd.ClowdJobInvocation{}
	assert.NoError(t, client.Get(context.Background(), types.NamespacedName{
		Name:      "runner-cji-disabled",
		Namespace: ns,
	}, updated))

	assert.True(t, updated.Status.Completed)
	assert.Empty(t, updated.Status.JobMap)
	assert.True(t, GetJobsStatus(&batchv1.JobList{}, updated))

	jobList := &batchv1.JobList{}
	assert.NoError(t, client.List(context.Background(), jobList))
	assert.Empty(t, jobList.Items)
}

func TestGetJobsStatusWhenDisabled(t *testing.T) {
	cji := &crd.ClowdJobInvocation{
		Spec: crd.ClowdJobInvocationSpec{
			Disabled: true,
			Jobs:     []string{"hello-cji"},
		},
	}
	assert.True(t, GetJobsStatus(&batchv1.JobList{}, cji))
}

func TestCJIEnvOnlyChange(t *testing.T) {
	ctx := t.Context()
	app := &crd.ClowdApp{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "test", Generation: 1},
		Spec: crd.ClowdAppSpec{EnvName: "env", Jobs: []crd.Job{{
			Name: "sql",
			PodSpec: crd.PodSpec{
				Image: "busybox:1",
				Env:   []corev1.EnvVar{{Name: "SQL_JOB_FILE", Value: "first.sql"}},
			},
		}}},
		Status: crd.ClowdAppStatus{Generation: 1},
	}
	cji := &crd.ClowdJobInvocation{
		ObjectMeta: metav1.ObjectMeta{Name: "sql", Namespace: app.Namespace,
			Annotations: map[string]string{ExpectedImageTagAnnotation: "1"}},
		Spec: crd.ClowdJobInvocationSpec{AppName: app.Name, Jobs: []string{"sql"}, RunOnNotReady: true},
	}
	env := &crd.ClowdEnvironment{ObjectMeta: metav1.ObjectMeta{Name: app.Spec.EnvName}}
	c := fake.NewClientBuilder().WithScheme(Scheme).WithObjects(app, cji, env).
		WithStatusSubresource(cji, app).Build()
	r := &ClowdJobInvocationReconciler{Client: c, APIReader: c, Scheme: Scheme, Recorder: record.NewFakeRecorder(100)}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cji)}
	reconcile := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, req.NamespacedName, cji))
	}
	checkJob := func(count int, file string) batchv1.Job {
		t.Helper()
		var jobs batchv1.JobList
		require.NoError(t, c.List(ctx, &jobs))
		require.Len(t, jobs.Items, count)
		require.Len(t, cji.Status.JobMap, 1)
		for _, job := range jobs.Items {
			if _, ok := cji.Status.JobMap[job.Name]; ok {
				hash, err := computeCJIJobHash(app, cji)
				require.NoError(t, err)
				require.Equal(t, hash, cji.Annotations[JobSpecHashAnnotation])
				require.Equal(t, hash, job.Annotations[JobSpecHashAnnotation])
				require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "SQL_JOB_FILE", Value: file})
				return job
			}
		}
		t.Fatal("current Job missing from JobMap")
		return batchv1.Job{}
	}

	reconcile()
	first := checkJob(1, "first.sql")
	first.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, c.Status().Update(ctx, &first))
	reconcile()
	require.True(t, cji.Status.Completed)

	app.Spec.Jobs[0].PodSpec.Env[0].Value = "second.sql"
	app.Generation++
	require.NoError(t, c.Update(ctx, app))
	_, err := r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "has not been reconciled")
	require.NoError(t, c.Get(ctx, req.NamespacedName, cji))
	require.Contains(t, cji.Status.JobMap, first.Name)
	app.Status.Generation = app.Generation
	require.NoError(t, c.Status().Update(ctx, app))
	reconcile()
	require.False(t, cji.Status.Completed)
	checkJob(2, "second.sql")
	reconcile()
	second := checkJob(2, "second.sql")

	// The replacement may still be pending. Even when conditions stay the
	// same the status update must persist the new JobMap.
	app.Spec.Jobs[0].PodSpec.Env[0].Value = "third.sql"
	require.NoError(t, c.Update(ctx, app))
	reconcile()
	third := checkJob(3, "third.sql")
	require.Equal(t, new(true), third.Spec.Suspend)

	// Reverting the env is another change. Preserve both intermediate
	// environments and release them in order, including after a failure.
	app.Spec.Jobs[0].PodSpec.Env[0].Value = "first.sql"
	require.NoError(t, c.Update(ctx, app))
	reconcile()
	fourth := checkJob(4, "first.sql")
	require.Equal(t, new(true), fourth.Spec.Suspend)
	second.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	require.NoError(t, c.Status().Update(ctx, &second))
	reconcile()
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(&third), &third))
	require.Equal(t, new(false), third.Spec.Suspend)
	fourth = checkJob(4, "first.sql")
	require.Equal(t, new(true), fourth.Spec.Suspend)
	third.Status.Conditions = first.Status.Conditions
	require.NoError(t, c.Status().Update(ctx, &third))
	reconcile()
	fourth = checkJob(4, "first.sql")
	require.Equal(t, new(false), fourth.Spec.Suspend)

	// An old invocation pinned to another image must not run on rollout.
	app.Spec.Jobs[0].PodSpec.Image = "busybox:2"
	require.NoError(t, c.Update(ctx, app))
	reconcile()
	var jobs batchv1.JobList
	require.NoError(t, c.List(ctx, &jobs))
	require.Len(t, jobs.Items, 4)
}

// Exercise the manager's ClowdApp watch against a real API server. After the
// first Job completes, the only write made by the test is to the ClowdApp.
func (suite *TestSuite) TestCJIAppWatch() {
	t := suite.T()
	ctx := t.Context()
	meta := metav1.ObjectMeta{Name: "job-watch", Namespace: "default"}
	env := createClowdEnvironment(meta)
	env.Spec.Providers.Kafka = crd.KafkaConfig{Mode: "none"}
	env.Spec.Providers.Database.Mode = "none"
	env.Spec.Providers.Logging.Mode = "none"
	env.Spec.Providers.ObjectStore.Mode = "none"
	env.Spec.Providers.InMemoryDB.Mode = "none"
	require.NoError(t, k8sClient.Create(ctx, &env))
	app := &crd.ClowdApp{
		ObjectMeta: meta,
		Spec: crd.ClowdAppSpec{EnvName: env.Name, Jobs: []crd.Job{{
			Name: "sql", PodSpec: crd.PodSpec{Image: "busybox:1", Env: []corev1.EnvVar{{Name: "SQL_JOB_FILE", Value: "first.sql"}}},
		}}},
	}
	require.NoError(t, k8sClient.Create(ctx, app))
	cji := &crd.ClowdJobInvocation{
		ObjectMeta: meta,
		Spec:       crd.ClowdJobInvocationSpec{AppName: app.Name, Jobs: []string{"sql"}, RunOnNotReady: true},
	}
	require.NoError(t, k8sClient.Create(ctx, cji))
	key := client.ObjectKeyFromObject(cji)
	var jobs batchv1.JobList
	waitForJobs := func(count int) {
		t.Helper()
		require.Eventually(t, func() bool {
			return k8sClient.List(ctx, &jobs, client.InNamespace(meta.Namespace), client.MatchingLabels{"clowdjob": cji.Name}) == nil && len(jobs.Items) == count
		}, 20*time.Second, 100*time.Millisecond)
	}
	waitForJobs(1)
	first := jobs.Items[0].DeepCopy()
	first.Status.Succeeded = 1
	first.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, k8sClient.Status().Update(ctx, first))
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, key, cji) == nil && cji.Status.Completed
	}, 10*time.Second, 100*time.Millisecond)
	require.NotEmpty(t, cji.Annotations[JobSpecHashAnnotation])

	require.NoError(t, k8sClient.Get(ctx, key, app))
	before := app.DeepCopy()
	app.Spec.Jobs[0].PodSpec.Env[0].Value = "second.sql"
	require.NoError(t, k8sClient.Patch(ctx, app, client.MergeFrom(before)))
	waitForJobs(2)
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, key, cji) == nil && !cji.Status.Completed && len(cji.Status.JobMap) == 1
	}, 10*time.Second, 100*time.Millisecond)
	require.NotContains(t, cji.Status.JobMap, first.Name)
	for _, job := range jobs.Items {
		if job.Name != first.Name {
			require.Contains(t, cji.Status.JobMap, job.Name)
			require.Contains(t, job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "SQL_JOB_FILE", Value: "second.sql"})
		}
	}
}
