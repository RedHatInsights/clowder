# Job and CronJob Support

Jobs and CronJobs are currently enabled as part of the ClowdApp spec. The
``jobs`` field contains a list of all currently defined jobs. The spec for a 
job is documented in the [Clowder API reference](https://redhatinsights.github.io/clowder/clowder/dev/api_reference.html#k8s-api-github-com-redhatinsights-clowder-apis-cloud-redhat-com-v1alpha1-clowdjobinvocation).

Jobs and CronJobs are split by a ``schedule`` field inside your job. If the job
has a ``schedule``, it is assumed to be a CronJob. If not, Clowder runs your 
job as a standard Job resource. Note that Jobs run as soon as they are applied. 

Jobs that need to be run at some arbitrary point in the future are run by a 
ClowdJobInvocation.

## Invoking Jobs via ClowdJobInvocation

Jobs can be triggered by applying a ``ClowdJobInvocation`` CRD to the cluster. 
Clowder will read the resource and run the specified Jobs.

Below is an example of a ClowdJobInvocation, or CJI for short. It is followed 
by a sample ClowdApp with the definition of the "curl" job. Notice that the 
``appName`` in the CJI matches the ``name`` of the ClowdApp. The ``jobs`` list
also corresponds to the ``jobs`` field in the ClowdApp. ``curl`` is a job 
hosted by the ClowdApp and the CJI will use that to find all the data it needs 
to invoke and apply the job. 

```yaml
apiVersion: cloud.redhat.com/v1alpha1
kind: ClowdJobInvocation
metadata:
  name: tester
spec:
  appName: sample-app
  jobs:
    - curl
```

```yaml
apiVersion: v1
kind: Template
metadata:
  name: sample-app
objects:
- apiVersion: cloud.redhat.com/v1alpha1
  kind: ClowdApp
  metadata:
    name: sample-app
  spec:
    envName: env-debugger
    deployments:
    - name: api
      minReplicas: 1
      webServices:
        public:
          enabled: true
      podSpec:
        image: quay.io/bholifie/simpleserver
        readinessProbe:
          failureThreshold: 3
          httpGet:
            path: /
            port: 8000
            scheme: HTTP
          initialDelaySeconds: 10
          periodSeconds: 10
          successThreshold: 1
          timeoutSeconds: 5
    jobs:
      - name: hello-twenty
        schedule: "*/20 * * * *"
        parallelism: 2
        completions: 2
        podSpec:
          name: hello
          image: busybox
          args:
          - /bin/sh
          - -c
          - date; echo Hello from the Cron Job
      - name: curl
        podSpec:
          name: getter
          image: busybox
          args:
          - /bin/sh
          - -c
          - wget sample-app-api.debugger.svc:8000/
      - name: coming-soon
        podSpec:
          name: hello
          image: busybox
          args:
          - /bin/sh
          - -c
          - date; echo I'm ready!
```

To apply a CJI, run  ``oc apply -f cji.yml``

A CJI can then be checked by ``oc get cji``

### Deploying changes to a one-off Job

**Use one trigger per deployment** unless you explicitly pair the Job and
invocation as described below.

- **To run with new settings**, change the Job's environment and keep the
  existing ClowdJobInvocation (CJI) name. For example, change
  `SQL_JOB_FILE` and leave `CJI_UID` unchanged. Clowder requests another
  run of the affected Job.
- **To rerun the same settings**, keep the environment unchanged and bump
  `CJI_UID` to create a fresh CJI. This requests a run of every Job
  referenced by that CJI.

Check the **rendered CJI name**. For example, with
`sql-${IMAGE_TAG}-${CJI_UID}`, changing either parameter creates a new
name. If the template generates a random `CJI_UID` by default, explicitly
set it to the current suffix for an environment-only change. Omitting it
can trigger a second run.

Environment changes include variables declared on the main container and
init containers. Rotating the contents of a referenced Secret or ConfigMap
does not change the declaration.

#### Why combining both triggers can run a Job twice

Without pairing, Clowder allows ten seconds for related writes to arrive.
A new CJI can therefore wait up to ten seconds from creation even when
only `CJI_UID` changed. This window does not delay scheduled CronJobs.
If the new CJI arrives first and the image is unchanged, Clowder can start
the Job with the previous environment before the ClowdApp update arrives.
It then queues another run with the new environment. For a SQL Job this
could execute the previous script again. If the app arrives first, a late
CJI can request a second run with the new environment. A deliberate retry
within the ten-second window can also be combined with the automatic run.

#### Pairing a Job and invocation in one deployment

When a deployment changes the invocation name and environment together,
Kubernetes may deliver the CJI and ClowdApp in either order. The CJI refers
to the Job by name and does not contain its environment. To request one
run with the new environment, put the rendered CJI name in the
`clowder.redhat.com/invocation` annotation on both the CJI and every
referenced Job. For example, use these fields in an OpenShift template.

```yaml
# ClowdApp spec
jobs:
  - name: sql
    podSpec:
      metadata:
        annotations:
          clowder.redhat.com/invocation: sql-${IMAGE_TAG}-${CJI_UID}
      image: ${IMAGE}:${IMAGE_TAG}
      env:
        - name: SQL_JOB_FILE
          value: ${SQL_JOB_FILE}
---
# ClowdJobInvocation
metadata:
  name: sql-${IMAGE_TAG}-${CJI_UID}
  annotations:
    clowder.redhat.com/invocation: sql-${IMAGE_TAG}-${CJI_UID}
    clowder.redhat.com/expected-image-tag: ${IMAGE_TAG}
spec:
  appName: sample-app
  jobs:
    - sql
```

If the CJI arrives first, its annotation tells Clowder to wait even when
the existing ClowdApp has no annotation yet. If the ClowdApp arrives first,
the previous invocation does not run the new environment. Clowder checks
again every five seconds while the names differ. It will keep waiting if
the matching definition never arrives. Check both annotations if a run is
stuck. Keep both annotations in the template on subsequent deployments.

For a separate manual retry of a paired Job, create a differently named
CJI without the invocation annotation. It runs once with the current
environment. The named deployment continues to handle later environment
changes.

#### Queued runs and upgrades

When a run is still active, Clowder creates a suspended Job for each changed
environment it observes and releases these Jobs in order after the preceding
Job succeeds or fails. Keep the owning CJIs and Jobs until the queue drains.
Intermediate edits that Kubernetes coalesces before reconciliation cannot be
recovered. The CJI's `status.jobMap` tracks the latest requested Job for
each name. A completed CJI can include failed Jobs.

On upgrade, Clowder can initialize tracking for an existing invocation when
its owned Job carries a matching spec hash. If the old spec cannot be verified,
create a fresh CJI to establish the baseline. Upgrading alone does not replay
historical Jobs.

## Running IQE Tests with ClowdJobs

Part of the mission for jobs was to empower developers to run the full suite
of testing on their local machine. Using ClowdJobInvocations, developers can
now run smoke tests locally and on a remote cluster. In order to get everything
setup correctly for the full smoke tests, we need to do the following:

1. Ensure your app's iqe plugin is configured to read from cdappconfig. Please feel 
free to use this [inventory MR as a reference](https://gitlab.cee.redhat.com/insights-qe/iqe-host-inventory-plugin/-/merge_requests/514/diffs). 
2. Use `bonfire` to deploy your app into an ephemeral namespace.
3. Use `bonfire deploy-iqe-cji` to deploy a CJI into the namespace.
