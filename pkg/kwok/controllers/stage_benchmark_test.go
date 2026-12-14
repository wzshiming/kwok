/*
Copyright 2026 The Kubernetes Authors.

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
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/utils/gotpl"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

// benchPod returns a pod that matches the pod-ready stage of the general pod stages.
func benchPod(containers int) *corev1.Pod {
	now := metav1.NewTime(time.Unix(1700000000, 0))
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "bench-pod-7d9f8b6c5-x2x4z", Namespace: "default", UID: "6b1e6c8e-2f4b-4c39-9c0e-0d1c1e7f2a10",
			ResourceVersion: "123456", CreationTimestamp: now,
			Labels:          map[string]string{"app": "bench", "pod-template-hash": "7d9f8b6c5", "tier": "backend"},
			Annotations:     map[string]string{"kubectl.kubernetes.io/restartedAt": "2023-11-14T22:13:20Z", "note": "some annotation value"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "bench-pod-7d9f8b6c5", UID: "1b1e6c8e-2f4b-4c39-9c0e-0d1c1e7f2a11"}},
		},
		Spec: corev1.PodSpec{NodeName: "kwok-node-0", ServiceAccountName: "default",
			Tolerations: []corev1.Toleration{{Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
			Volumes:     []corev1.Volume{{Name: "kube-api-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}}}}}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending, QOSClass: corev1.PodQOSBurstable, PodIP: "10.244.0.5", HostIP: "10.0.0.1", PodIPs: []corev1.PodIP{{IP: "10.244.0.5"}}, HostIPs: []corev1.HostIP{{IP: "10.0.0.1"}},
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodInitialized, Status: corev1.ConditionTrue, LastTransitionTime: now},
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: now},
			},
		},
	}
	for i := 0; i < containers; i++ {
		name := fmt.Sprintf("container-%d", i)
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name: name, Image: "registry.example.com/team/app:v1.2.3", Args: []string{"--flag=a", "--flag=b"},
			Env:   []corev1.EnvVar{{Name: "A", Value: "1"}, {Name: "B", Value: "2"}, {Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}},
			Ports: []corev1.ContainerPort{{ContainerPort: int32(8080 + i), Protocol: corev1.ProtocolTCP}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
			VolumeMounts: []corev1.VolumeMount{{Name: "kube-api-access", MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true}},
		})
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: name, Image: "registry.example.com/team/app:v1.2.3",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
		})
	}
	return pod
}

// benchStages loads the general pod stages, extraSteps patch steps are appended to each stage.
func benchStages(b *testing.B, extraSteps int) lifecycle.Lifecycle {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "..", "..", "..")
	dir := filepath.Join(root, "kustomize", "stage", "pod", "general")
	var paths []string
	for _, n := range []string{"pod-create", "pod-init-container-running", "pod-init-container-completed", "pod-ready", "pod-complete", "pod-delete"} {
		paths = append(paths, filepath.Join(dir, n+".yaml"))
	}
	objs, err := config.Load(context.Background(), paths...)
	if err != nil {
		b.Fatal(err)
	}
	stages := config.FilterWithType[*internalversion.Stage](objs)
	if len(stages) != len(paths) {
		b.Fatalf("loaded %d stages", len(stages))
	}
	for _, s := range stages {
		for i := 0; i < extraSteps; i++ {
			s.Spec.Steps = append(s.Spec.Steps,
				internalversion.StageStep{Patch: &internalversion.StagePatch{Root: "metadata", Template: fmt.Sprintf("annotations:\n  step-%d: {{ .metadata.name | Quote }}\n", i)}})
		}
	}
	lc, err := lifecycle.NewLifecycle(stages)
	if err != nil {
		b.Fatal(err)
	}
	return lc
}

// benchFuncs replaces the funcs that PodController provides.
var benchFuncs = gotpl.FuncMap{
	"NodeIP": func() string { return "10.0.0.1" }, "PodIP": func() string { return "10.244.0.5" },
	"NodeIPWith": func(string) string { return "10.0.0.1" }, "PodIPWith": func(string, bool, string, string, string) string { return "10.244.0.5" },
	"NodeIPsWith": func(string) []string { return []string{"10.0.0.1"} }, "PodIPsWith": func(string, bool, string, string, string) []string { return []string{"10.244.0.5"} },
}

// One full stage execution, as preprocess + playStage do it for a pod.
func benchStage(b *testing.B, containers, extraSteps int) {
	lc := benchStages(b, extraSteps)
	renderer := gotpl.NewRenderer(benchFuncs)
	pod := benchPod(containers)
	ctx := context.Background()
	now := time.Now()
	patches := 0
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		event := &lifecycle.Event{Labels: pod.Labels, Annotations: pod.Annotations, Data: pod}
		stage, err := lc.Match(ctx, event)
		if err != nil || stage == nil {
			b.Fatalf("match: %v %v", stage, err)
		}
		if i == 0 && stage.Name() != "pod-ready" {
			b.Fatalf("matched %s", stage.Name())
		}
		_, _, _ = stage.Delay(ctx, event, now)
		patches += runSteps(b, stage, pod, event, renderer)
	}
	b.StopTimer()
	b.ReportMetric(float64(patches)/float64(b.N), "patches/op")
}

// BenchmarkStage benchmarks matching a pod against the stages and playing the matched stage.
func BenchmarkStage(b *testing.B) {
	for _, containers := range []int{1, 5} {
		for _, extra := range []int{0, 3} {
			b.Run(fmt.Sprintf("containers=%d/steps=%d", containers, 1+extra), func(b *testing.B) {
				benchStage(b, containers, extra)
			})
		}
	}
}

// runSteps runs the steps of the stage like PodController.playStage does.
func runSteps(b *testing.B, stage *lifecycle.Stage, pod *corev1.Pod, event *lifecycle.Event, renderer gotpl.Renderer) int {
	n := 0
	_, err := stage.DoSteps(0, pod.Finalizers, event, renderer,
		func(*internalversion.StageEvent) error { return nil },
		func() error { return nil },
		func(patch *lifecycle.Patch) error {
			changed, err := checkNeedPatchWithTyped(pod, event, patch.Data, patch.Type)
			if err != nil {
				return err
			}
			if changed {
				n++
			}
			return nil
		},
		func(*lifecycle.Apply) error { return nil })
	if err != nil {
		b.Fatal(err)
	}
	return n
}
