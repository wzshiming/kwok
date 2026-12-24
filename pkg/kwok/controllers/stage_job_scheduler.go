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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/resourceversion"

	"sigs.k8s.io/kwok/pkg/utils/informer"
	"sigs.k8s.io/kwok/pkg/utils/queue"
)

// resourceVersioned is the subset of a resource needed to order stage jobs by resource version.
type resourceVersioned interface {
	comparable
	GetResourceVersion() string
}

// keyState is the state of one object.
type keyState[T resourceVersioned] struct {
	// version is the newest version known of the object: the one of an event, or the one of our own write.
	version string
	// watched is the newest version that the watch delivered. While it is older than version, the events before our
	// own write are still on their way.
	watched string
	// next is the job to play next. It is in the queue, unless it is parked.
	next *resourceStageJob[T]
	// parked tells that next came out of the queue while running was still played. Done puts it back.
	parked bool
	// running is the job that a worker plays.
	running *resourceStageJob[T]
}

// seen tells that an event of this version says nothing new: it is older than the newest version known,
// or it is the version of the job that waits or of the one that is played.
func (st *keyState[T]) seen(resourceVersion string) bool {
	return older(resourceVersion, st.version) ||
		st.next != nil && st.next.Resource.GetResourceVersion() == resourceVersion ||
		st.running != nil && st.running.Resource.GetResourceVersion() == resourceVersion
}

// idle tells that nothing is left to remember: no job waits or is played, and the watch has caught up with our writes.
func (st *keyState[T]) idle() bool {
	return st.next == nil && st.running == nil && !older(st.watched, st.version)
}

// resultEvent is the type of the event that playStage sends itself with the result of its write, for a Stage with
// immediateNextStage. It does not come from the watch, so older events of the watch can still follow it.
const resultEvent informer.EventType = "RESULT"

// A fresh job has the highest priority (weight 0), so a retry, which has weight 1, never blocks a new job.
const (
	freshJobWeight = 0
	retryJobWeight = 1
)

// stageJobScheduler keeps, for each object, the job to play next and the job that is played. It plays one job per
// object at a time, and the job that waits is always the one of the newest event. An event that is older than our
// own write is dropped, because that write already covers it.
//
// An object has a state only while a job of it waits or is played, or while the watch has not caught up with our
// last write.
type stageJobScheduler[T resourceVersioned] struct {
	queue queue.WeightDelayingQueue[resourceStageJob[T]]

	mut  sync.Mutex
	keys map[string]*keyState[T]
}

func newStageJobScheduler[T resourceVersioned](clock queue.Clock) *stageJobScheduler[T] {
	return &stageJobScheduler[T]{
		queue: queue.NewWeightDelayingQueue[resourceStageJob[T]](clock),
		keys:  map[string]*keyState[T]{},
	}
}

// Watched records the version of an event that the watch delivered, also when no Stage matches the event.
func (s *stageJobScheduler[T]) Watched(key, resourceVersion string) {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[key]
	if st == nil {
		return
	}
	if !older(resourceVersion, st.watched) {
		st.watched = resourceVersion
	}
	if !older(resourceVersion, st.version) {
		st.version = resourceVersion
	}
	if st.idle() {
		delete(s.keys, key)
	}
}

// Seen tells that Offer would drop an event of this version. It changes nothing.
func (s *stageJobScheduler[T]) Seen(key, resourceVersion string) bool {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[key]
	return st != nil && st.seen(resourceVersion)
}

// Offer makes the job of a new event the next job of its object, in place of the one that waits.
func (s *stageJobScheduler[T]) Offer(job resourceStageJob[T], delay time.Duration) {
	s.mut.Lock()
	defer s.mut.Unlock()

	resourceVersion := job.Resource.GetResourceVersion()
	st := s.keys[job.Key]
	switch {
	case st == nil:
		st = &keyState[T]{watched: resourceVersion}
		s.keys[job.Key] = st
	case st.seen(resourceVersion):
		return
	}
	st.version = resourceVersion
	s.setNext(st, job, freshJobWeight, delay)
}

// Take waits for the next job that is due and marks it as the one played for its object.
func (s *stageJobScheduler[T]) Take(ctx context.Context) (job resourceStageJob[T], ok bool) {
	for {
		job, ok = s.queue.GetOrWaitWithDone(ctx.Done())
		if !ok {
			return job, false
		}
		if s.start(job) {
			return job, true
		}
	}
}

// start tells whether a job that came out of the queue is played now.
func (s *stageJobScheduler[T]) start(job resourceStageJob[T]) bool {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[job.Key]
	if st == nil || st.next == nil || *st.next != job {
		// The job was replaced or canceled after it became ready, when the queue cannot remove it any more.
		return false
	}
	if st.running != nil {
		st.parked = true
		return false
	}
	st.running, st.next = st.next, nil
	return true
}

// Done ends a job that Take returned. wrote is the resource version of the last write of the job, or empty.
// The job that waits is played next, unless our write already covers it. Only when no job waits is the job
// queued again after retryAfter, if it is set.
func (s *stageJobScheduler[T]) Done(job resourceStageJob[T], wrote string, retryAfter *time.Duration) {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[job.Key]
	if st == nil || st.running == nil || *st.running != job {
		// The object was deleted while the job was played.
		return
	}
	st.running = nil

	if older(st.version, wrote) {
		st.version = wrote
	}
	if st.next != nil && older(st.next.Resource.GetResourceVersion(), wrote) {
		if !st.parked {
			s.queue.Cancel(*st.next)
		}
		st.next, st.parked = nil, false
	}

	switch {
	case st.next != nil:
		if st.parked {
			st.parked = false
			s.queue.AddWeightAfter(*st.next, freshJobWeight, 0)
		}
	case retryAfter != nil:
		s.setNext(st, job, retryJobWeight, *retryAfter)
	case st.idle():
		delete(s.keys, job.Key)
	}
}

// Cancel forgets an object that is gone. A job that is still played ends without effect.
func (s *stageJobScheduler[T]) Cancel(key string) {
	s.mut.Lock()
	defer s.mut.Unlock()

	if st := s.keys[key]; st != nil && st.next != nil && !st.parked {
		s.queue.Cancel(*st.next)
	}
	delete(s.keys, key)
}

// setNext replaces the job that waits and puts the new one into the queue. The caller holds the mutex.
func (s *stageJobScheduler[T]) setNext(st *keyState[T], job resourceStageJob[T], weight int, delay time.Duration) {
	if st.next != nil && !st.parked {
		s.queue.Cancel(*st.next)
	}
	st.next, st.parked = &job, false
	s.queue.AddWeightAfter(job, weight, delay)
}

// older tells that version a is older than b. Versions that cannot be compared, like an empty one, are not older.
func older(a, b string) bool {
	c, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && c < 0
}
