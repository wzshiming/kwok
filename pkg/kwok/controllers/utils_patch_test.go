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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

func testPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pod",
			Labels: map[string]string{"app": "test"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "c1",
					Ports: []corev1.ContainerPort{
						{ContainerPort: 80, Protocol: corev1.ProtocolTCP},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "c1", RestartCount: 1},
			},
		},
	}
}

func Test_checkNeedPatchWithTyped(t *testing.T) {
	tests := []struct {
		name      string
		patch     string
		patchType types.PatchType
		want      bool
	}{
		{"smp no change", `{"status":{"phase":"Pending"}}`, types.StrategicMergePatchType, false},
		{"smp change", `{"status":{"phase":"Running"}}`, types.StrategicMergePatchType, true},
		{"smp zero value of omitempty field", `{"status":{"message":""}}`, types.StrategicMergePatchType, false},
		{"smp same quantity in another format", `{"spec":{"containers":[{"name":"c1","resources":{"requests":{"cpu":"1000m"}}}]}}`, types.StrategicMergePatchType, false},
		{"smp merge list by key no change", `{"status":{"containerStatuses":[{"name":"c1","restartCount":1}]}}`, types.StrategicMergePatchType, false},
		{"smp merge list by key change", `{"status":{"containerStatuses":[{"name":"c1","restartCount":2}]}}`, types.StrategicMergePatchType, true},
		{"smp number merge key", `{"spec":{"containers":[{"name":"c1","ports":[{"containerPort":80,"protocol":"TCP"}]}]}}`, types.StrategicMergePatchType, false},
		{"smp delete absent field", `{"metadata":{"annotations":null}}`, types.StrategicMergePatchType, false},
		{"smp delete label", `{"metadata":{"labels":{"app":null}}}`, types.StrategicMergePatchType, true},
		{"smp retain keys directive", `{"metadata":{"$retainKeys":["name"]}}`, types.StrategicMergePatchType, true},
		{"smp nested replace directive no change", `{"metadata":{"labels":{"$patch":"replace","app":"test"}}}`, types.StrategicMergePatchType, false},
		{"smp nested replace directive change", `{"metadata":{"labels":{"$patch":"replace","other":"x"}}}`, types.StrategicMergePatchType, true},
		{"smp replace list item", `{"spec":{"containers":[{"name":"c1","ports":[{"containerPort":81}]}]}}`, types.StrategicMergePatchType, true},
		{"smp replace directive", `{"status":{"$patch":"replace","phase":"Pending"}}`, types.StrategicMergePatchType, true},
		{"merge no change", `{"status":{"phase":"Pending","message":""}}`, types.MergePatchType, false},
		{"merge change", `{"status":{"phase":"Running"}}`, types.MergePatchType, true},
		{"json patch no change", `[{"op":"replace","path":"/status/phase","value":"Pending"}]`, types.JSONPatchType, false},
		{"json patch change", `[{"op":"replace","path":"/status/phase","value":"Running"}]`, types.JSONPatchType, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := testPod()
			event := &lifecycle.Event{Data: pod}
			before, err := event.JSONStandard()
			if err != nil {
				t.Fatal(err)
			}
			beforeCopy := deepCopyAny(before)

			// Run twice to make sure the cached data is not modified by the check.
			for i := 0; i != 2; i++ {
				got, err := checkNeedPatchWithTyped(pod, event, []byte(tt.patch), tt.patchType)
				if err != nil {
					t.Fatal(err)
				}
				if got != tt.want {
					t.Errorf("checkNeedPatchWithTyped() = %v, want %v", got, tt.want)
				}
			}

			after, _ := event.JSONStandard()
			if !equalAny(beforeCopy, after) {
				t.Errorf("cached data of the event was modified")
			}
		})
	}
}

func Test_checkNeedPatch(t *testing.T) {
	obj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]any{
				"name": "pod",
			},
			"status": map[string]any{
				"phase": "Pending",
				"containerStatuses": []any{
					map[string]any{"name": "c1", "restartCount": int64(1)},
				},
			},
		},
	}
	schema, err := strategicpatch.NewPatchMetaFromStruct(&corev1.Pod{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		patch     string
		patchType types.PatchType
		want      bool
	}{
		{"smp no change", `{"status":{"containerStatuses":[{"name":"c1","restartCount":1}]}}`, types.StrategicMergePatchType, false},
		{"smp change", `{"status":{"containerStatuses":[{"name":"c1","restartCount":2}]}}`, types.StrategicMergePatchType, true},
		{"merge no change", `{"status":{"phase":"Pending"}}`, types.MergePatchType, false},
		{"merge change", `{"status":{"phase":"Running"}}`, types.MergePatchType, true},
		{"json patch no change", `[{"op":"replace","path":"/status/phase","value":"Pending"}]`, types.JSONPatchType, false},
		{"json patch change", `[{"op":"replace","path":"/status/phase","value":"Running"}]`, types.JSONPatchType, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := &lifecycle.Event{Data: obj}
			got, err := checkNeedPatch(event, []byte(tt.patch), tt.patchType, schema)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("checkNeedPatch() = %v, want %v", got, tt.want)
			}
		})
	}
}

func deepCopyAny(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = deepCopyAny(e)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = deepCopyAny(e)
		}
		return out
	}
	return v
}

func equalAny(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, e := range a {
			if !equalAny(e, b[k]) {
				return false
			}
		}
		return true
	case []any:
		b, ok := b.([]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !equalAny(a[i], b[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}
