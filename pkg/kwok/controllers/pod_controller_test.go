/*
Copyright 2022 The Kubernetes Authors.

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
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/fake"

	podfast "sigs.k8s.io/kwok/kustomize/stage/pod/fast"
	"sigs.k8s.io/kwok/pkg/apis/internalversion"
	"sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/kwok/pkg/config/resources"
	"sigs.k8s.io/kwok/pkg/log"
	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/slices"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

const (
	defaultNodeIP  = "10.0.0.1"
	defaultPodCIDR = "10.100.0.0/24"

	secondNodeIP  = "172.0.0.1"
	secondPodCIDR = "172.100.0.0/24"
)

func TestPodController(t *testing.T) {
	clientset := fake.NewClientset(
		&corev1.Node{
			Name:              "node0",
			CreationTimestamp: metav1.Now(),
		},
		&corev1.Node{
			Name:              "node1",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.NodeSpec{
				PodCIDR: secondPodCIDR,
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{
					{
						Type:    corev1.NodeInternalIP,
						Address: secondNodeIP,
					},
				},
			},
		},
		&corev1.Pod{
			Name:              "pod0",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node0",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "xxxx",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "xxxx",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "pod-with-host-network",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				HostNetwork: true,
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node0",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
		&corev1.Pod{
			Name:              "pod-with-node1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
				NodeName: "node1",
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
			},
		},
	)

	wantHostIPFunc := func(node corev1.Node) string {
		nodeIP := defaultNodeIP
		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				nodeIP = addr.Address
				break
			}
		}
		return nodeIP
	}

	wantPodCIDRFunc := func(node corev1.Node) string {
		podCIDR := defaultPodCIDR
		if node.Spec.PodCIDR != "" {
			podCIDR = node.Spec.PodCIDR
		}
		return podCIDR
	}
	nodeGetFunc := func(nodeName string) (*NodeInfo, bool) {
		_, err := clientset.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
		if err != nil {
			return nil, false
		}

		nodeInfo := &NodeInfo{}
		return nodeInfo, true
	}

	podStages, _ := slices.MapWithError([]string{
		podfast.DefaultPodReady,
		podfast.DefaultPodComplete,
		podfast.DefaultPodDelete,
	}, config.UnmarshalWithType[*internalversion.Stage, string])

	ctx := context.Background()
	ctx = log.NewContext(ctx, log.NewLogger(os.Stderr, log.LevelDebug))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	t.Cleanup(func() {
		cancel()
		time.Sleep(time.Second)
	})

	nodeCh := make(chan informer.Event[*corev1.Node], 1)
	nodesCli := clientset.CoreV1().Nodes()
	nodesInformer := informer.NewInformer[*corev1.Node, *corev1.NodeList](nodesCli)
	nodeCache, err := nodesInformer.WatchWithCache(ctx, informer.Option{}, nodeCh)
	if err != nil {
		t.Fatal(fmt.Errorf("failed to watch nodes: %w", err))
	}

	// Wait for node cache to sync
	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		_, ok := nodeCache.Get("node0")
		if !ok {
			return false, nil
		}
		_, ok = nodeCache.Get("node1")
		if !ok {
			return false, nil
		}
		return true, nil
	}, wait.WithContinueOnError(5))
	if err != nil {
		t.Fatal(fmt.Errorf("failed to wait for node cache sync: %w", err))
	}

	lc, _ := lifecycle.NewLifecycle(podStages)
	annotationSelector, _ := labels.Parse("fake=custom")
	pods, err := NewPodController(PodControllerConfig{
		TypedClient:                           clientset,
		NodeCacheGetter:                       nodeCache,
		NodeIP:                                defaultNodeIP,
		CIDR:                                  defaultPodCIDR,
		DisregardStatusWithAnnotationSelector: annotationSelector.String(),
		Lifecycle:                             resources.NewStaticGetter(lc),
		NodeGetFunc:                           nodeGetFunc,
		PlayStageParallelism:                  2,
	})
	if err != nil {
		t.Fatal(fmt.Errorf("new pods controller error: %w", err))
	}

	podsCh := make(chan informer.Event[*corev1.Pod], 1)
	podsCli := clientset.CoreV1().Pods(corev1.NamespaceAll)
	podsInformer := informer.NewInformer[*corev1.Pod, *corev1.PodList](podsCli)
	err = podsInformer.Watch(ctx, informer.Option{
		FieldSelector: fields.OneTermNotEqualSelector("spec.nodeName", "").String(),
	}, podsCh)
	if err != nil {
		t.Fatal(fmt.Errorf("watch pods error: %w", err))
	}

	err = pods.Start(ctx, podsCh)
	if err != nil {
		t.Fatal(fmt.Errorf("start pods controller error: %w", err))
	}

	listNodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("list nodes error: %w", err))
	}
	for _, node := range listNodes.Items {
		if _, ok := nodeGetFunc(node.Name); ok {
			wantPodCIRD := wantPodCIDRFunc(node)
			wantHostIP := wantHostIPFunc(node)

			if node.Spec.PodCIDR != "" {
				if node.Spec.PodCIDR != wantPodCIRD {
					t.Fatal(fmt.Errorf("want node %s podCIDR=%s, got %s", node.Name, node.Spec.PodCIDR, wantPodCIRD))
				}
			} else {
				if defaultPodCIDR != wantPodCIRD {
					t.Fatal(fmt.Errorf("want node %s podCIDR=%s, got %s", node.Name, defaultPodCIDR, wantPodCIRD))
				}
			}

			if len(node.Status.Addresses) != 0 {
				if node.Status.Addresses[0].Address != wantHostIP {
					t.Fatal(fmt.Errorf("want node %s address=%s, got %s", node.Name, node.Status.Addresses[0].Address, wantHostIP))
				}
			} else {
				if defaultNodeIP != wantHostIP {
					t.Fatal(fmt.Errorf("want node %s address=%s, got %s", node.Name, defaultNodeIP, wantHostIP))
				}
			}
		}
	}

	time.Sleep(1 * time.Second)
	_, err = clientset.CoreV1().Pods("default").Create(ctx, &corev1.Pod{
		Name:              "pod1",
		Namespace:         "default",
		CreationTimestamp: metav1.Now(),
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "1",
					Image: "test-image",
				},
			},
			NodeName: "node0",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("create pod1 error: %w", err))
	}

	var list *corev1.PodList
	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		list, err = clientset.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list pods error: %w", err)
		}
		if len(list.Items) != 5 {
			return false, fmt.Errorf("want 5 pods, got %d", len(list.Items))
		}

		for index, pod := range list.Items {
			if _, ok := nodeGetFunc(pod.Spec.NodeName); ok {
				if pod.Status.Phase != corev1.PodRunning {
					return false, fmt.Errorf("want pod %s phase is running, got %s", pod.Name, pod.Status.Phase)
				}

				node, err := clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
				if err != nil {
					return false, fmt.Errorf("get node %s error: %w", pod.Spec.NodeName, err)
				}

				if pods.need(&list.Items[index]) {
					wantHostIP := wantHostIPFunc(*node)
					wantPodCIRD := wantPodCIDRFunc(*node)
					if pod.Status.HostIP != wantHostIP {
						return false, fmt.Errorf("want pod %s hostIP=%s, got %s", pod.Name, wantHostIP, pod.Status.HostIP)
					}
					if pod.Spec.HostNetwork {
						if pod.Status.PodIP != wantHostIP {
							return false, fmt.Errorf("want pod %s podIP=%s, got %s", pod.Name, wantHostIP, pod.Status.PodIP)
						}
					} else {
						cidr, _ := utilsnet.ParseCIDR(wantPodCIRD)
						if !cidr.Contains(net.ParseIP(pod.Status.PodIP)) {
							return false, fmt.Errorf("want pod %s podIP=%s in %s, got not", pod.Name, pod.Status.PodIP, wantPodCIRD)
						}
					}
				}
			} else if pod.Status.Phase == corev1.PodRunning {
				return false, fmt.Errorf("want pod %s phase is not running, got %s", pod.Name, pod.Status.Phase)
			}
		}
		return true, nil
	}, wait.WithContinueOnError(5))
	if err != nil {
		t.Fatal(err)
	}

	pod1, err := clientset.CoreV1().Pods("default").Get(ctx, "pod1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("get pod1 error: %w", err))
	}
	pod1.Annotations = map[string]string{
		"fake": "custom",
	}
	pod1.Status.Reason = "custom"
	_, err = clientset.CoreV1().Pods("default").Update(ctx, pod1, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("update pod1 error: %w", err))
	}

	pod1, err = clientset.CoreV1().Pods("default").Get(ctx, "pod1", metav1.GetOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("get pod1 error: %w", err))
	}
	if pod1.Status.Reason != "custom" {
		t.Fatal(fmt.Errorf("pod1 status reason not custom"))
	}

	pod, ok := slices.Find(list.Items, func(pod corev1.Pod) bool {
		return pod.Name == "pod0"
	})
	if !ok {
		t.Fatal(fmt.Errorf("not found pod0"))
	}
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	_, err = clientset.CoreV1().Pods("default").Update(ctx, &pod, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(fmt.Errorf("delete pod error: %w", err))
	}

	err = wait.Poll(ctx, func(ctx context.Context) (done bool, err error) {
		list, err = clientset.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list pods error: %w", err)
		}
		if len(list.Items) != 4 {
			return false, fmt.Errorf("want 4 pods, got %d", len(list.Items))
		}
		return true, nil
	}, wait.WithContinueOnError(10))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPodControllerMarkExistingPodIP(t *testing.T) {
	const (
		// node is the node that the controller plays the stages of pods for
		node = "node0"
		// readOnlyNode is the node whose pods are only watched by the controller
		readOnlyNode = "node1"
	)
	tests := []struct {
		name string
		// podCIDRs is the pod CIDRs of the nodes, the default CIDR is used if it is empty
		podCIDRs []string
		// existingNode is the node of the pod that got its IPs before the controller started
		existingNode string
		// existing is the status of the pod that got its IPs before the controller started
		existing corev1.PodStatus
		// want is the IPs that a new pod is expected to get while the existing pod is there
		want []corev1.PodIP
		// wantRecycled is the IPs that are expected to be reused after the existing pod is deleted
		wantRecycled []string
	}{
		{
			name:         "pod IP in the default CIDR",
			existingNode: node,
			existing: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: "10.100.0.1",
			},
			want:         []corev1.PodIP{{IP: "10.100.0.2"}},
			wantRecycled: []string{"10.100.0.1"},
		},
		{
			name:         "pod IPs in the CIDRs of the node",
			podCIDRs:     []string{secondPodCIDR, "fd00::/64"},
			existingNode: node,
			existing: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: "172.100.0.1",
				PodIPs: []corev1.PodIP{
					{IP: "172.100.0.1"},
					{IP: "fd00:0:0:0:0:0:0:1"},
				},
			},
			want:         []corev1.PodIP{{IP: "172.100.0.2"}, {IP: "fd00::2"}},
			wantRecycled: []string{"172.100.0.1", "fd00::1"},
		},
		{
			name:         "pod IP of a pod on a read only node",
			existingNode: readOnlyNode,
			existing: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: "10.100.0.1",
			},
			want:         []corev1.PodIP{{IP: "10.100.0.2"}},
			wantRecycled: []string{"10.100.0.1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()

			existing := &corev1.Pod{
				Name:      "existing",
				Namespace: "default",
				Spec: corev1.PodSpec{
					NodeName: tt.existingNode,
				},
				Status: tt.existing,
			}
			pending := &corev1.Pod{
				Name:      "pending",
				Namespace: "default",
				Spec: corev1.PodSpec{
					NodeName: node,
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
				},
			}
			clientset := fake.NewClientset(
				&corev1.Node{
					Name: node,
					Spec: corev1.NodeSpec{
						PodCIDRs: tt.podCIDRs,
					},
				},
				&corev1.Node{
					Name: readOnlyNode,
					Spec: corev1.NodeSpec{
						PodCIDRs: tt.podCIDRs,
					},
				},
				existing,
				pending,
			)

			nodesInformer := informer.NewInformer[*corev1.Node, *corev1.NodeList](clientset.CoreV1().Nodes())
			nodeCache, err := nodesInformer.WatchWithCache(ctx, informer.Option{}, nil)
			if err != nil {
				t.Fatal(fmt.Errorf("failed to watch nodes: %w", err))
			}
			eventually(t, "node cache to sync", func() bool {
				_, ok0 := nodeCache.Get(node)
				_, ok1 := nodeCache.Get(readOnlyNode)
				return ok0 && ok1
			})

			podReady, err := config.UnmarshalWithType[*internalversion.Stage](podfast.DefaultPodReady)
			if err != nil {
				t.Fatal(err)
			}
			lc, err := lifecycle.NewLifecycle([]*internalversion.Stage{podReady})
			if err != nil {
				t.Fatal(err)
			}
			pods, err := NewPodController(PodControllerConfig{
				TypedClient:     clientset,
				NodeCacheGetter: nodeCache,
				NodeIP:          defaultNodeIP,
				CIDR:            defaultPodCIDR,
				Lifecycle:       resources.NewStaticGetter(lc),
				NodeGetFunc: func(string) (*NodeInfo, bool) {
					return &NodeInfo{}, true
				},
				ReadOnlyFunc: func(nodeName string) bool {
					return nodeName == readOnlyNode
				},
				PlayStageParallelism: 1,
			})
			if err != nil {
				t.Fatal(fmt.Errorf("new pods controller error: %w", err))
			}

			podsCh := make(chan informer.Event[*corev1.Pod])
			err = pods.Start(ctx, podsCh)
			if err != nil {
				t.Fatal(fmt.Errorf("start pods controller error: %w", err))
			}

			// The existing pod does not match any stage, it is only seen by the watch.
			podsCh <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: existing}
			podsCh <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: pending}

			var got *corev1.Pod
			eventually(t, "the pending pod to be running", func() bool {
				got, err = clientset.CoreV1().Pods(pending.Namespace).Get(ctx, pending.Name, metav1.GetOptions{})
				return err == nil && got.Status.Phase == corev1.PodRunning
			})
			if !reflect.DeepEqual(got.Status.PodIPs, tt.want) {
				t.Fatalf("want pod %s podIPs=%v, got %v", got.Name, tt.want, got.Status.PodIPs)
			}

			podsCh <- informer.Event[*corev1.Pod]{Type: informer.Deleted, Object: existing}
			// The channel is not buffered, the deletion has been handled once the next event is received.
			podsCh <- informer.Event[*corev1.Pod]{Type: informer.Sync, Object: got}

			recycled, err := pods.funcPodIPsWith(node, false, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(recycled, tt.wantRecycled) {
				t.Fatalf("want the IPs of the deleted pod %v to be reused, got %v", tt.wantRecycled, recycled)
			}
		})
	}
}
