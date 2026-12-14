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
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"reflect"
	"strings"
	"sync"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/strategicpatch"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
	"sigs.k8s.io/kwok/pkg/utils/wait"
)

type ipPool struct {
	mut    sync.Mutex
	used   map[string]struct{}
	usable map[string]struct{}
	cidr   *net.IPNet
	index  int
}

func newIPPool(cidr *net.IPNet) *ipPool {
	return &ipPool{
		used:   make(map[string]struct{}),
		usable: make(map[string]struct{}),
		cidr:   cidr,
	}
}

func (i *ipPool) new() string {
	for {
		i.index++
		ip := utilsnet.AddIP(i.cidr.IP, i.index).String()

		if _, ok := i.used[ip]; ok {
			continue
		}

		i.used[ip] = struct{}{}
		i.usable[ip] = struct{}{}
		return ip
	}
}

func (i *ipPool) Get() string {
	i.mut.Lock()
	defer i.mut.Unlock()
	ip := ""
	if len(i.usable) != 0 {
		for s := range i.usable {
			ip = s
			break
		}
	}
	if ip == "" {
		ip = i.new()
	}
	delete(i.usable, ip)
	i.used[ip] = struct{}{}
	return ip
}

func (i *ipPool) Put(ip string) {
	i.mut.Lock()
	defer i.mut.Unlock()
	if !i.cidr.Contains(net.ParseIP(ip)) {
		return
	}
	delete(i.used, ip)
	i.usable[ip] = struct{}{}
}

func (i *ipPool) Use(ip string) {
	i.mut.Lock()
	defer i.mut.Unlock()
	if !i.cidr.Contains(net.ParseIP(ip)) {
		return
	}
	i.used[ip] = struct{}{}
}

func labelsParse(selector string) (labels.Selector, error) {
	if selector == "" {
		return nil, nil
	}
	return labels.Parse(selector)
}

type resourceStageJob[T any] struct {
	Resource T
	// Event is the event the Stage was matched with, its Data is Resource.
	// It caches the serialized forms of Resource, so they can be reused by the steps of the Stage.
	Event *lifecycle.Event
	Stage *lifecycle.Stage
	Key   string
	// RetryCount is used for tracking the retry times of a job.
	// Must be initialized to 0.
	RetryCount *uint64
	// StepIndex is used to record what has been executed.
	// Must be initialized to 0.
	StepIndex *uint64
}

// defaultBackoff provides a backoff setting for kwok controllers to apply failed jobs
func defaultBackoff() wait.Backoff {
	return wait.Backoff{Duration: 1 * time.Second, Factor: 2.0, Jitter: 0.2, Cap: 32 * time.Minute}
}

// backoffDelayByStep calculates the backoff delay period based on steps
func backoffDelayByStep(steps uint64, c wait.Backoff) time.Duration {
	delay := math.Min(
		float64(c.Duration)*math.Pow(c.Factor, float64(steps)),
		float64(c.Cap))
	return wait.Jitter(time.Duration(delay), c.Jitter)
}

// shouldRetry determines if a certain error needs to be retried
func shouldRetry(err error) bool {
	// if apiserver is not reachable
	if utilnet.IsConnectionRefused(err) {
		return true
	}
	// if it is a network issue reported by apiserver side
	if apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTooManyRequests(err) {
		return true
	}
	// ignore all other cases
	return false
}

// checkNeedPatchWithTyped checks if the typed object needs to be patched.
// The event must have been created from obj.
func checkNeedPatchWithTyped[T any](obj T, event *lifecycle.Event, patchData []byte, patchType types.PatchType) (bool, error) {
	switch patchType {
	case types.JSONPatchType:
		return checkNeedJSONPatch(event, patchData)
	case types.StrategicMergePatchType:
		return checkNeedStrategicMergePatchWithTyped(obj, event, patchData)
	case types.MergePatchType:
		return checkNeedMergePatchWithTyped[T](event, patchData)
	}
	return false, fmt.Errorf("unknown patch type %s", patchType)
}

// checkNeedPatch checks if the object of the event needs to be patched.
func checkNeedPatch(event *lifecycle.Event, patchData []byte, patchType types.PatchType, schema strategicpatch.LookupPatchMeta) (bool, error) {
	switch patchType {
	case types.JSONPatchType:
		return checkNeedJSONPatch(event, patchData)
	case types.StrategicMergePatchType:
		return checkNeedStrategicMergePatchWithMeta(event, patchData, schema)
	case types.MergePatchType:
		return checkNeedMergePatch(event, patchData)
	}
	return false, fmt.Errorf("unknown patch type %s", patchType)
}

// strategicMergePatchMap applies the strategic merge patch to the cached JSON form of the event's object.
// The result is a new map, the cached JSON form of the event is not modified.
func strategicMergePatchMap(event *lifecycle.Event, patchData []byte, schema strategicpatch.LookupPatchMeta) (original, sum map[string]any, err error) {
	standard, err := event.JSONStandard()
	if err != nil {
		return nil, nil, err
	}
	original, ok := standard.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected object type %T", standard)
	}

	// Decode with the same number representation as the original, so that the result can be compared.
	var patch map[string]any
	err = json.Unmarshal(patchData, &patch)
	if err != nil {
		return nil, nil, err
	}

	// The merge modifies the original map in place, so work on a copy.
	sum, err = strategicpatch.StrategicMergeMapPatchUsingLookupPatchMeta(copyForPatch(original, patch), patch, schema)
	if err != nil {
		return nil, nil, err
	}
	return original, sum, nil
}

// copyForPatch returns a copy of original that the patch can be merged into
// without modifying original.
// A merge only modifies the parts of original that the patch has keys for,
// so only those parts are copied, the rest is shared with original.
func copyForPatch(original, patch map[string]any) map[string]any {
	for k := range patch {
		if strings.HasPrefix(k, "$") {
			// Directives like $retainKeys, $setElementOrder or $deleteFromPrimitiveList
			// can modify keys other than their own, copy everything at this level.
			return runtime.DeepCopyJSON(original)
		}
	}

	out := make(map[string]any, len(original))
	for k, v := range original {
		out[k] = v
	}
	for k, p := range patch {
		v, ok := original[k]
		if !ok {
			continue
		}
		vm, ok1 := v.(map[string]any)
		pm, ok2 := p.(map[string]any)
		if ok1 && ok2 {
			out[k] = copyForPatch(vm, pm)
			continue
		}
		out[k] = runtime.DeepCopyJSONValue(v)
	}
	return out
}

// checkNeedStrategicMergePatchWithTyped checks if the typed object needs to be patched
func checkNeedStrategicMergePatchWithTyped[T any](obj T, event *lifecycle.Event, patchData []byte) (bool, error) {
	schema, err := strategicpatch.NewPatchMetaFromStruct(obj)
	if err != nil {
		return false, err
	}

	original, sum, err := strategicMergePatchMap(event, patchData, schema)
	if err != nil {
		return false, err
	}

	// The patch does not change anything at all.
	if reflect.DeepEqual(original, sum) {
		return false, nil
	}

	// The patch may still only change the representation and not the value of the object,
	// e.g. setting a field to its zero value, so compare after the round trip through the typed object.
	sumData, err := json.Marshal(sum)
	if err != nil {
		return false, err
	}
	return changedAfterTypedRoundTrip[T](event, sumData)
}

// checkNeedMergePatchWithTyped checks if the typed object needs to be patched
func checkNeedMergePatchWithTyped[T any](event *lifecycle.Event, patchData []byte) (bool, error) {
	original, err := event.JSON()
	if err != nil {
		return false, err
	}

	sum, err := jsonpatch.MergePatch(original, patchData)
	if err != nil {
		return false, err
	}

	return changedAfterTypedRoundTrip[T](event, sum)
}

// changedAfterTypedRoundTrip reports whether sum decoded into T is different from the object of the event.
func changedAfterTypedRoundTrip[T any](event *lifecycle.Event, sum []byte) (bool, error) {
	original, err := event.JSON()
	if err != nil {
		return false, err
	}

	var tmp T
	err = json.Unmarshal(sum, &tmp)
	if err != nil {
		return false, err
	}

	dist, err := json.Marshal(tmp)
	if err != nil {
		return false, err
	}

	return !bytes.Equal(original, dist), nil
}

// checkNeedJSONPatch checks if the object needs to be patched
func checkNeedJSONPatch(event *lifecycle.Event, patchData []byte) (bool, error) {
	original, err := event.JSON()
	if err != nil {
		return false, err
	}

	patch, err := jsonpatch.DecodePatch(patchData)
	if err != nil {
		return false, err
	}

	sum, err := patch.Apply(original)
	if err != nil {
		return false, err
	}

	if bytes.Equal(original, sum) {
		return false, nil
	}

	return true, nil
}

func checkNeedStrategicMergePatchWithMeta(event *lifecycle.Event, patchData []byte, schema strategicpatch.LookupPatchMeta) (bool, error) {
	original, sum, err := strategicMergePatchMap(event, patchData, schema)
	if err != nil {
		return false, err
	}

	if reflect.DeepEqual(original, sum) {
		return false, nil
	}

	return true, nil
}

func checkNeedMergePatch(event *lifecycle.Event, patchData []byte) (bool, error) {
	original, err := event.JSON()
	if err != nil {
		return false, err
	}

	sum, err := jsonpatch.MergePatch(original, patchData)
	if err != nil {
		return false, err
	}

	if bytes.Equal(sum, original) {
		return false, nil
	}

	return true, nil
}
