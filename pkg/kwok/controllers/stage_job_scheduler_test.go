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
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"

	"sigs.k8s.io/kwok/pkg/utils/lifecycle"
)

type fakeObj struct{ rv string }

func (o *fakeObj) GetResourceVersion() string { return o.rv }

type testJob = resourceStageJob[*fakeObj]

func newTestJob(key, rv string) testJob {
	return testJob{Resource: &fakeObj{rv: rv}, Key: key, RetryCount: new(uint64), StepIndex: new(uint64)}
}

func newTestScheduler() (*stageJobScheduler[*fakeObj], *clocktesting.FakeClock) {
	fc := clocktesting.NewFakeClock(time.Now())
	return newStageJobScheduler[*fakeObj](fc), fc
}

// takeWithin returns the next job, or ok=false when no job is ready within the time.
func takeWithin(s *stageJobScheduler[*fakeObj], d time.Duration) (testJob, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return s.Take(ctx)
}

// take returns the next job, or ok=false when no job is ready after a short wait.
func take(s *stageJobScheduler[*fakeObj]) (testJob, bool) {
	return takeWithin(s, 200*time.Millisecond)
}

// mustTake fails the test when no job is ready. It waits long, because a slow machine can delay the queue.
func mustTake(t *testing.T, s *stageJobScheduler[*fakeObj]) testJob {
	t.Helper()
	job, ok := takeWithin(s, 5*time.Second)
	if !ok {
		t.Fatal("no job is ready, want one")
	}
	return job
}

func mustNotTake(t *testing.T, s *stageJobScheduler[*fakeObj]) {
	t.Helper()
	if job, ok := take(s); ok {
		t.Fatalf("got the job of version %s, want none", job.Resource.rv)
	}
}

// step moves the fake clock once the delay queue waits for it.
func step(t *testing.T, fc *clocktesting.FakeClock, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !fc.HasWaiters() {
		if time.Now().After(deadline) {
			t.Fatal("the delay queue did not wait for the clock")
		}
		time.Sleep(time.Millisecond)
	}
	fc.Step(d)
}

func TestOfferOlderCannotReplaceNewer(t *testing.T) {
	s, _ := newTestScheduler()
	first := newTestJob("a", "5")
	s.Offer(first, 0)
	s.Offer(newTestJob("a", "4"), 0)
	s.Offer(newTestJob("a", "5"), 0)

	got := mustTake(t, s)
	if got != first {
		t.Fatalf("got version %s, want the first job of version 5", got.Resource.rv)
	}
	mustNotTake(t, s)
}

func TestOfferNewerReplacesWaiting(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "4"), 0)
	newer := newTestJob("a", "5")
	s.Offer(newer, 0)

	got := mustTake(t, s)
	if got != newer {
		t.Fatalf("got version %s, want 5", got.Resource.rv)
	}
	mustNotTake(t, s)
}

// A job that is due while another job of the object is played is parked, and it is played when that job ends.
func TestTwoWorkersOneKey(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)

	second := newTestJob("a", "2")
	s.Offer(second, 0)
	mustNotTake(t, s)

	s.Done(first, "", nil)
	got := mustTake(t, s)
	if got != second {
		t.Fatalf("got version %s, want 2", got.Resource.rv)
	}
}

func TestParkedJobIsReplacedByNewer(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)

	s.Offer(newTestJob("a", "2"), 0)
	mustNotTake(t, s)
	newer := newTestJob("a", "3")
	s.Offer(newer, 0)

	s.Done(first, "", nil)
	if got := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want 3", got.Resource.rv)
	}
	mustNotTake(t, s)
}

func TestParkedJobOlderThanWriteIsDropped(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)

	s.Offer(newTestJob("a", "2"), 0)
	mustNotTake(t, s)

	s.Done(first, "3", nil)
	if s.has("a") {
		t.Fatal("the parked job of version 2 is kept, want it dropped")
	}
	mustNotTake(t, s)
}

func TestCancelForgetsParkedJob(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)

	s.Offer(newTestJob("a", "2"), 0)
	mustNotTake(t, s)

	s.Cancel("a")
	s.Done(first, "3", nil)
	mustNotTake(t, s)
	if got := s.size(); got != 0 {
		t.Fatalf("size = %d after Cancel, want 0", got)
	}
}

func TestDelayedOlderAfterWrite(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)
	s.Done(first, "3", nil)

	s.Offer(newTestJob("a", "2"), 0)
	if s.has("a") {
		t.Fatal("the late event of version 2 is queued, want it dropped")
	}
	mustNotTake(t, s)

	echo := newTestJob("a", "3")
	s.Offer(echo, 0)
	if got := mustTake(t, s); got != echo {
		t.Fatalf("got version %s, want the echo of version 3", got.Resource.rv)
	}
}

func TestWaitingOlderThanWriteIsDropped(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)
	s.Offer(newTestJob("a", "2"), 0)
	s.Done(first, "3", nil)

	if s.has("a") {
		t.Fatal("the waiting job of version 2 is kept, want it dropped")
	}
	mustNotTake(t, s)
}

// A job that is offered while another job of the object is played is in the queue from the start, so its delay runs
// while it waits.
func TestWaitingJobKeepsItsDelay(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)
	waiting := newTestJob("a", "2")
	s.Offer(waiting, 10*time.Second)

	// the retry of another job that is due at the same time has the lower priority of a retry
	s.Offer(newTestJob("b", "1"), 0)
	retried := mustTake(t, s)
	retryAfter := 10 * time.Second
	s.Done(retried, "", &retryAfter)

	fc.Step(4 * time.Second)
	s.Done(first, "", nil)
	mustNotTake(t, s)

	step(t, fc, 5*time.Second)
	mustNotTake(t, s)

	// the job waited 4 seconds while the first one was played, so 6 seconds are left, and it is a fresh job: it comes
	// out before the retry
	step(t, fc, time.Second)
	if got := mustTake(t, s); got != waiting {
		t.Fatalf("got %s/%s, want the waiting job of key a first", got.Key, got.Resource.rv)
	}
	if got := mustTake(t, s); got != retried {
		t.Fatalf("got %s/%s, want the retry of key b second", got.Key, got.Resource.rv)
	}
}

func TestNewerEventReplacesRetry(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)
	newer := newTestJob("a", "2")
	s.Offer(newer, 0)

	backoff := time.Second
	s.Done(first, "", &backoff)
	if got := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want the newer version 2", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)
}

// The job wrote version 3 and then failed. The event of another writer, version 2, is older than that write, so
// nothing newer waits and the job is retried.
func TestRetryAfterPartialWrite(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)
	s.Offer(newTestJob("a", "2"), 0)

	backoff := time.Second
	s.Done(first, "3", &backoff)
	mustNotTake(t, s)

	step(t, fc, backoff)
	got := mustTake(t, s)
	if got != first {
		t.Fatalf("got version %s, want the retry of the first job", got.Resource.rv)
	}
}

// The job wrote version 3 and then failed, and the event of that write matched another Stage. The event is the
// newest state of the object, so its job is played and the retry is dropped. The Stage of an event is not compared:
// with Stages from the cluster, two matches of the same Stage do not have to return the same pointer.
func TestNewerEventOfAnotherStageReplacesRetry(t *testing.T) {
	s, fc := newTestScheduler()
	first := newTestJob("a", "1")
	first.Stage = &lifecycle.Stage{}
	s.Offer(first, 0)
	first = mustTake(t, s)

	other := newTestJob("a", "3")
	other.Stage = &lifecycle.Stage{}
	s.Offer(other, 0)

	backoff := time.Second
	s.Done(first, "3", &backoff)
	if got := mustTake(t, s); got != other {
		t.Fatalf("got version %s, want the job of the event of version 3", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)
}

func TestDeleteRecreateWhileRunning(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	old := mustTake(t, s)

	s.Cancel("a")
	recreated := newTestJob("a", "2")
	s.Offer(recreated, 0)

	backoff := time.Second
	s.Done(old, "9", &backoff)

	got := mustTake(t, s)
	if got != recreated {
		t.Fatalf("got version %s, want the job of the re-created object", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)

	s.Done(got, "", nil)
	newer := newTestJob("a", "5")
	s.Offer(newer, 0)
	if got := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want 5: the write of the old job must not count", got.Resource.rv)
	}
}

func TestDoneFreesTheStateOfAnObjectThatWasNotWritten(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	s.Done(mustTake(t, s), "", nil)
	if got := s.size(); got != 0 {
		t.Fatalf("size = %d after a job that wrote nothing, want 0", got)
	}

	s.Offer(newTestJob("b", "1"), 0)
	s.Done(mustTake(t, s), "3", nil)
	if got := s.size(); got != 1 {
		t.Fatalf("size = %d after a job that wrote, want 1: the written version is kept until its event comes", got)
	}
}

// The version of a write is only kept until the watch delivers an event that is not older. After that no older
// event can follow, so nothing is kept for an object without a job.
func TestStateIsFreedOnceTheWatchCatchesUp(t *testing.T) {
	for _, rv := range []string{"3", "4"} {
		t.Run(rv, func(t *testing.T) {
			s, _ := newTestScheduler()
			s.Offer(newTestJob("a", "1"), 0)
			s.Done(mustTake(t, s), "3", nil)

			s.Watched("a", "2")
			if !s.Seen("a", "2") {
				t.Fatal("the event of version 2 is not skipped, want it skipped: our write of version 3 covers it")
			}
			s.Watched("a", rv)
			if s.Seen("a", rv) {
				t.Fatalf("the event of version %s is skipped, want it handled", rv)
			}
			if got := s.size(); got != 0 {
				t.Fatalf("size = %d after the event of version %s, want 0", got, rv)
			}
		})
	}
}

// The event of our write can come before the job ends. Then there is nothing to wait for.
func TestEventOfOurWriteBeforeDoneFreesTheState(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	first := mustTake(t, s)

	// no Stage matches the event, so it is not offered
	s.Watched("a", "3")
	s.Done(first, "3", nil)
	if got := s.size(); got != 0 {
		t.Fatalf("size = %d, want 0: the event of the write was delivered already", got)
	}
}

// A later job that writes nothing does not end the wait for the watch: the late event of version 2 is still dropped.
func TestLateEventAfterAJobThatWroteNothing(t *testing.T) {
	t.Run("retry", func(t *testing.T) {
		s, fc := newTestScheduler()
		s.Offer(newTestJob("a", "1"), 0)
		backoff := time.Second
		s.Done(mustTake(t, s), "3", &backoff)
		step(t, fc, backoff)
		s.Done(mustTake(t, s), "", nil)
		if !s.Seen("a", "2") {
			t.Fatal("the late event of version 2 is not skipped after the retry")
		}
	})
	t.Run("result of our write", func(t *testing.T) {
		s, _ := newTestScheduler()
		s.Offer(newTestJob("a", "1"), 0)
		first := mustTake(t, s)
		s.Offer(newTestJob("a", "3"), 0)
		s.Done(first, "3", nil)
		s.Done(mustTake(t, s), "", nil)
		if !s.Seen("a", "2") {
			t.Fatal("the late event of version 2 is not skipped after the job of our own result")
		}
		s.Watched("a", "3")
		if got := s.size(); got != 0 {
			t.Fatalf("size = %d after the watch caught up, want 0", got)
		}
	})
}

func TestOpaqueVersionPlays(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	s.Done(mustTake(t, s), "3", nil)

	opaque := newTestJob("a", "abc")
	s.Offer(opaque, 0)
	if got := mustTake(t, s); got != opaque {
		t.Fatalf("got version %s, want abc", got.Resource.rv)
	}

	s.Offer(newTestJob("b", "1"), 0)
	first := mustTake(t, s)
	waiting := newTestJob("b", "x")
	s.Offer(waiting, 0)
	s.Done(first, "3", nil)
	if got := mustTake(t, s); got != waiting {
		t.Fatalf("got version %s, want the waiting version x", got.Resource.rv)
	}
}

func TestEqualEchoPasses(t *testing.T) {
	s, _ := newTestScheduler()
	s.Offer(newTestJob("a", "1"), 0)
	s.Done(mustTake(t, s), "3", nil)

	echo := newTestJob("a", "3")
	s.Offer(echo, 0)
	if got := mustTake(t, s); got != echo {
		t.Fatalf("got version %s, want 3", got.Resource.rv)
	}
}

// A version that cannot be compared is accepted, except when it is the same string as the one of the waiting job: a resync
// of the same object must not restart the delay of its job.
func TestOfferSameOpaqueVersionIsDropped(t *testing.T) {
	s, _ := newTestScheduler()
	first := newTestJob("a", "abc")
	s.Offer(first, 0)
	s.Offer(newTestJob("a", "abc"), 0)
	s.Offer(newTestJob("b", ""), 0)
	second := newTestJob("b", "")
	s.Offer(second, 0)

	got := map[string]testJob{}
	for range 2 {
		job := mustTake(t, s)
		got[job.Key] = job
	}
	if got["a"] != first {
		t.Fatal("the job of a was replaced by an event of the same version")
	}
	if got["b"] == second {
		t.Fatal("the job of b was replaced by an event of the same empty version")
	}
	mustNotTake(t, s)
}

// An event that is not newer than the version that the running job plays says nothing new, so it must not wait and replace the
// retry of that job.
func TestOfferNotNewerThanRunningIsDropped(t *testing.T) {
	s, fc := newTestScheduler()
	s.Offer(newTestJob("a", "5"), 0)
	first := mustTake(t, s)

	s.Offer(newTestJob("a", "4"), 0)
	s.Offer(newTestJob("a", "5"), 0)
	if s.waits("a") {
		t.Fatal("an event that is not newer than the running job waits")
	}

	newer := newTestJob("a", "6")
	s.Offer(newer, 0)
	if !s.waits("a") {
		t.Fatal("a newer event does not wait")
	}

	backoff := time.Second
	s.Done(first, "", &backoff)
	if got := mustTake(t, s); got != newer {
		t.Fatalf("got version %s, want the newer event", got.Resource.rv)
	}
	fc.Step(2 * backoff)
	mustNotTake(t, s)
}

func TestSeenMatchesOffer(t *testing.T) {
	written := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "1"), 0)
		s.Done(mustTake(t, s), "3", nil)
		return func() {}
	}
	waiting := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "5"), 0)
		return func() {}
	}
	behindRunning := func(s *stageJobScheduler[*fakeObj]) func() {
		s.Offer(newTestJob("a", "1"), 0)
		first := mustTake(t, s)
		s.Offer(newTestJob("a", "5"), 0)
		return func() { s.Done(first, "", nil) }
	}
	tests := []struct {
		name  string
		setup func(*stageJobScheduler[*fakeObj]) func()
		rv    string
		want  bool
	}{
		{"older than written", written, "2", true},
		{"equal to written", written, "3", false},
		{"newer than written", written, "4", false},
		{"opaque against written", written, "abc", false},
		{"older than waiting", waiting, "4", true},
		{"equal to waiting", waiting, "5", true},
		{"newer than waiting", waiting, "6", false},
		{"older than waiting behind running", behindRunning, "4", true},
		{"equal to waiting behind running", behindRunning, "5", true},
		{"equal to running", behindRunning, "1", true},
		{"newer than waiting behind running", behindRunning, "6", false},
		{"unknown key", func(*stageJobScheduler[*fakeObj]) func() { return func() {} }, "1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestScheduler()
			finish := tt.setup(s)

			got := s.Seen("a", tt.rv)
			offered := newTestJob("a", tt.rv)
			s.Offer(offered, 0)
			finish()
			played := false
			for {
				job, ok := take(s)
				if !ok {
					break
				}
				played = played || job == offered
				s.Done(job, "", nil)
			}

			if got != tt.want {
				t.Fatalf("Seen() = %v, want %v", got, tt.want)
			}
			if played == got {
				t.Fatalf("Seen() = %v but the offered job played = %v: Offer must drop exactly what Seen reports", got, played)
			}
		})
	}
}

func TestConcurrentOfferTake(t *testing.T) {
	const (
		keys    = 20
		perKey  = 200
		workers = 8
	)
	s := newStageJobScheduler[*fakeObj](clock.RealClock{})

	var (
		running  [keys]atomic.Int32
		seen     sync.Map
		played   [keys]atomic.Int64
		versions [keys]atomic.Int64
		wg       sync.WaitGroup
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var workersDone sync.WaitGroup
	for range workers {
		workersDone.Go(func() {
			for {
				job, ok := s.Take(ctx)
				if !ok {
					return
				}
				k, _ := strconv.Atoi(job.Key)
				if running[k].Add(1) > 1 {
					t.Errorf("two jobs run for key %s", job.Key)
				}
				if _, dup := seen.LoadOrStore(job, true); dup {
					t.Errorf("job %s/%s was returned twice", job.Key, job.Resource.rv)
				}
				v, _ := strconv.ParseInt(job.Resource.rv, 10, 64)
				for {
					p := played[k].Load()
					if v <= p || played[k].CompareAndSwap(p, v) {
						break
					}
				}
				running[k].Add(-1)
				s.Done(job, job.Resource.rv, nil)
			}
		})
	}

	for range workers {
		wg.Go(func() {
			for i := range perKey * keys / workers {
				k := i % keys
				v := versions[k].Add(1)
				s.Offer(newTestJob(strconv.Itoa(k), strconv.FormatInt(v, 10)), 0)
			}
		})
	}
	wg.Wait()

	// drain: the highest version of every key must have been played
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		done := true
		for k := range keys {
			if played[k].Load() != versions[k].Load() {
				done = false
			}
		}
		if done {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	workersDone.Wait()

	for k := range keys {
		if played[k].Load() != versions[k].Load() {
			t.Errorf("key %d: highest played version %d, highest offered %d", k, played[k].Load(), versions[k].Load())
		}
	}
}
