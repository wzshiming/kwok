# Pod Fast Stage

These Stages make the pod ready, completed or deleted.
They are suitable for scenarios such as scheduling and autoscaling.

The `pod-ready` Stage is applied to pods that are pending and do not have a `metadata.deletionTimestamp` set.
When applied, this Stage sets the `status.conditions`, `status.containerStatuses`, and `status.initContainerStatuses` fields for the pod,
as well as the `status.hostIP` and `status.podIP` fields. It will also set the `phase` and `startTime` fields, indicating that the pod is running and has been started.

The `pod-complete` Stage is applied to pods that are running, do not have a `metadata.deletionTimestamp` set,
and are owned by a Job. When applied, this Stage updates the `status.containerStatuses` field for the pod,
setting the ready and started fields to false and the `state.terminated` field to indicate that the pod has completed.
It also sets the `phase` field to Succeeded, indicating that the pod has completed successfully.

The `pod-delete` Stage is applied to pods that have a `metadata.deletionTimestamp` set.
When applied, this Stage deletes the pod with a single request. A pod with finalizers is gone once they are removed,
but is never reported as terminated. Use the [Pod General Stage](../general) if a controller waits for that, such as a Job with `podReplacementPolicy: Failed`.
