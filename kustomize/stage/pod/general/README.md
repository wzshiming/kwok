# Pod General Stage

These Stages simulate the status transitions a real kubelet reports, as observed on Kubernetes v1.37.
Use the [Pod Fast Stage](../fast) instead if only the result matters.

| Stage | Transition |
|-------|------------|
| `pod-create` | The sandbox is ready and all containers are waiting. |
| `pod-init-container-running` | Starts the next init container. A sidecar is ready immediately. |
| `pod-init-container-completed` | Completes the running init container. |
| `pod-ready` | Starts all containers. The Pod is not ready until its readiness gates are. |
| `pod-readiness-gates` | Keeps the status of `Ready` in sync with the readiness gates, which are set by their own controllers. |
| `pod-complete` | Completes the Pod of a Job, including its sidecars. |
| `pod-delete` | Terminates the containers within the grace period, then deletes the Pod. A Pod with finalizers stays terminated until they are removed. |

Each Stage can be configured per Pod with the annotations `<stage>.stage.kwok.x-k8s.io/delay`,
`<stage>.stage.kwok.x-k8s.io/jitter-delay` (not for `pod-delete`) and `<stage>.stage.kwok.x-k8s.io/weight`.
Failures can be injected with the [Pod Chaos Stages](../chaos).
