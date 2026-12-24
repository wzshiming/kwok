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
	// version is the newest version known: the one of an event, or the one of our own write.
	version string
	// watched is the newest version that the watch delivered. It is behind version until the watch delivers our write.
	watched string
	// running is the job that a worker plays.
	running *resourceStageJob[T]
	// next is the job to play next. It is in the queue, or it goes there with its delay once running ends.
	next  *resourceStageJob[T]
	delay time.Duration
}

// covers tells that an event of this version says nothing new: it is older than the newest version known,
// or a job of the same version waits or is played.
func (st *keyState[T]) covers(resourceVersion string) bool {
	return older(resourceVersion, st.version) ||
		st.next != nil && st.next.Resource.GetResourceVersion() == resourceVersion ||
		st.running != nil && st.running.Resource.GetResourceVersion() == resourceVersion
}

// resultEvent is the type of the event that playStage sends itself with the result of its write, for a Stage with
// immediateNextStage. It does not come from the watch, so it is not passed to Observe.
const resultEvent informer.EventType = "RESULT"

// A fresh job has the highest priority (weight 0), so a retry, which has weight 1, never blocks a new job.
const (
	freshJobWeight = 0
	retryJobWeight = 1
)

// stageJobScheduler plays one job per object at a time and keeps only the job of the newest event to play next.
// An event that is older than our own write is dropped, because that write already covers it.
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

// Observe records an event of the watch and tells whether it says something new. If not, it can be skipped.
func (s *stageJobScheduler[T]) Observe(key, resourceVersion string) bool {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[key]
	if st == nil {
		return true
	}
	if !older(resourceVersion, st.watched) {
		st.watched = resourceVersion
	}
	if st.covers(resourceVersion) {
		return false
	}
	st.version = resourceVersion
	s.forgetIdle(key, st)
	return true
}

// Offer makes the job of a new event the next job of its object, in place of the one that waits.
func (s *stageJobScheduler[T]) Offer(job resourceStageJob[T], delay time.Duration) {
	s.mut.Lock()
	defer s.mut.Unlock()

	resourceVersion := job.Resource.GetResourceVersion()
	st := s.keys[job.Key]
	if st == nil {
		st = &keyState[T]{watched: resourceVersion}
		s.keys[job.Key] = st
	} else if st.covers(resourceVersion) {
		return
	}

	if st.running == nil {
		if st.next != nil {
			s.queue.Cancel(*st.next)
		}
		s.queue.AddWeightAfter(job, freshJobWeight, delay)
	}
	st.version, st.next, st.delay = resourceVersion, &job, delay
}

// Take waits for the next job and marks it as the one played for its object.
func (s *stageJobScheduler[T]) Take(ctx context.Context) (resourceStageJob[T], bool) {
	for {
		job, ok := s.queue.GetOrWaitWithDone(ctx.Done())
		if !ok || s.start(job) {
			return job, ok
		}
	}
}

// start marks a job that came out of the queue as played. It returns false if the job was replaced or canceled
// after it became ready, when the queue cannot remove it any more.
func (s *stageJobScheduler[T]) start(job resourceStageJob[T]) bool {
	s.mut.Lock()
	defer s.mut.Unlock()

	st := s.keys[job.Key]
	if st == nil || st.next == nil || *st.next != job {
		return false
	}
	st.running, st.next = st.next, nil
	return true
}

// Done ends a job that Take returned. wrote is the resource version of its last write, or empty.
// The job that waits is queued, unless our write covers it. If none waits, the job is retried after retryAfter, if set.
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
		st.next = nil
	}

	if st.next != nil {
		s.queue.AddWeightAfter(*st.next, freshJobWeight, st.delay)
	} else if retryAfter != nil {
		st.next = &job
		s.queue.AddWeightAfter(job, retryJobWeight, *retryAfter)
	}
	s.forgetIdle(job.Key, st)
}

// Cancel forgets an object that is gone. A job that is still played ends without effect.
func (s *stageJobScheduler[T]) Cancel(key string) {
	s.mut.Lock()
	defer s.mut.Unlock()

	if st := s.keys[key]; st != nil && st.next != nil {
		s.queue.Cancel(*st.next)
	}
	delete(s.keys, key)
}

// forgetIdle frees the state of an object without a job, once the watch has delivered our last write.
// The caller holds the mutex.
func (s *stageJobScheduler[T]) forgetIdle(key string, st *keyState[T]) {
	if st.next == nil && st.running == nil && !older(st.watched, st.version) {
		delete(s.keys, key)
	}
}

// older tells that version a is older than b. Versions that cannot be compared, like an empty one, are not older.
func older(a, b string) bool {
	c, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && c < 0
}
