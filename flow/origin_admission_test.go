package flow

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestOriginCapacityHonorsLocalSharedHardAndLoweredLimits(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "capacity-a", testPolicy(), b).OriginAccount("queue", 3)
	c := controller(t, "capacity-b", testPolicy(), b).OriginAccount("queue", 1)
	defer a.Close()
	defer c.Close()
	a.SetHardLimit(2)
	require.Equal(t, 2, a.PublicationCapacity("http://a.test"))
	a.Observe("one", "http://a.test", "pending")
	require.Equal(t, 1, a.PublicationCapacity("http://a.test"))
	c.Observe("other", "http://a.test", "pending")
	require.Zero(t, a.PublicationCapacity("http://a.test"))
	require.NoError(t, b.SetLimits(ExecutionLimits{Concurrency: 8, HostConcurrency: 1}))
	c.Observe("other", "", "completed")
	require.Zero(t, a.PublicationCapacity("http://a.test"))
	require.Equal(t, 1, a.PublicationCapacity("http://b.test"))
	a.Observe("two", "http://b.test", "pending")
	require.Zero(t, a.PublicationCapacity("http://c.test"))
	require.True(t, a.PublicationReady("one", "http://a.test"), "existing durable replay is distinct from new-work capacity")
	a.Observe("one", "", "completed")
	require.Equal(t, 1, a.PublicationCapacity("http://c.test"))
	a.SetPaused(true)
	require.Zero(t, a.PublicationCapacity("http://c.test"))
}

func TestOriginAdmissionNotifiesOtherCrawlsAfterDurableRelease(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "wake-a", testPolicy(), b).OriginAccount("queue", 16)
	c := controller(t, "wake-b", testPolicy(), b).OriginAccount("queue", 16)
	defer a.Close()
	defer c.Close()
	changed := c.Changes()
	for _, id := range []string{"a", "b"} {
		release := takePublication(t, a, id, "http://busy.test", true)
		a.Observe(id, "http://busy.test", "pending")
		release()
	}
	select {
	case <-changed:
		t.Fatal("publication must not wake itself repeatedly")
	default:
	}
	require.False(t, c.PublicationReady("c", "http://busy.test"))
	a.Observe("a", "", "completed")
	select {
	case <-changed:
	default:
		t.Fatal("another crawl did not observe released shared capacity")
	}
	require.True(t, c.PublicationReady("c", "http://busy.test"))
	changed = c.Changes()
	a.Observe("a", "", "completed")
	select {
	case <-changed:
		t.Fatal("duplicate completion must not emit a capacity change")
	default:
	}
}

func TestProvisionalPublicationDoesNotWakePublisherItself(t *testing.T) {
	a := controller(t, "provisional", testPolicy()).OriginAccount("queue", 16)
	defer a.Close()
	changed := a.Changes()
	release := takePublication(t, a, "generation-wait", "http://busy.test", true)
	release()
	select {
	case <-changed:
		t.Fatal("failed speculative publication can repeatedly wake its own retry")
	default:
	}
	require.True(t, a.PublicationReady("retry", "http://busy.test"))
}

func TestOriginAdmissionSharesLimitsAndDeliveryOwnership(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "a", testPolicy(), b).OriginAccount("queue", 1)
	defer a.Close()
	c := controller(t, "b", testPolicy(), b).OriginAccount("queue", 16)
	defer c.Close()
	oneRelease := takePublication(t, a, "one", "http://a.test", true)
	duplicateRelease := takePublication(t, a, "one", "http://a.test", true)
	takePublication(t, a, "two", "http://a.test", false)
	twoRelease := takePublication(t, c, "two", "http://a.test", true)
	takePublication(t, c, "three", "http://a.test", false)
	a.Observe("one", "http://a.test", "pending")
	oneRelease()
	duplicateRelease()
	require.EqualValues(t, 1, a.Metrics()["origin_outstanding"])
	r, ok := a.TryLease("one", "http://a.test")
	require.True(t, ok)
	require.NoError(t, b.SetLimits(ExecutionLimits{Concurrency: 8, HostConcurrency: 1}))
	_, ok = c.TryLease("two", "http://a.test")
	require.False(t, ok)
	a.Observe("one", "", "completed")
	r()
	r()
	twoRelease()
	takePublication(t, a, "new", "http://a.test", true)
	a.Close()
	c.Close()
	require.Empty(t, b.originCounts)
}
func TestOriginAdmissionLegacyDebtHardLimitAndLateRelease(t *testing.T) {
	a := controller(t, "legacy", testPolicy()).OriginAccount("queue", 16)
	defer a.Close()
	for _, id := range []string{"a", "b", "c"} {
		a.Observe(id, "http://hot.test", "pending")
	}
	require.EqualValues(t, 2, a.Occupancy())
	ra, ok := a.TryLease("a", "http://hot.test")
	require.True(t, ok)
	rb, ok := a.TryLease("b", "http://hot.test")
	require.True(t, ok)
	_, ok = a.TryLease("c", "http://hot.test")
	require.False(t, ok)
	a.Observe("a", "", "completed")
	a.Observe("a", "http://cold.test", "pending")
	ra() // must not release a newer owner having the same durable URI key
	rc, ok := a.TryLease("a", "http://cold.test")
	require.True(t, ok)
	require.EqualValues(t, 2, a.Metrics()["origin_executing"])
	rb()
	rc()
	a.SetHardLimit(3)
	takePublication(t, a, "d", "http://other.test", false)
	a.Observe("b", "", "failed")
	dRelease := takePublication(t, a, "d", "http://other.test", true)
	dRelease()
	a.Close()
	require.Zero(t, a.Metrics()["origin_outstanding"])
}

func takePublication(t *testing.T, a *OriginAccount, id, origin string, want bool) func() {
	t.Helper()
	release, ok := a.TakePublication(id, origin)
	require.Equal(t, want, ok)
	if !ok {
		return func() {}
	}
	return release
}
func TestOriginAdmissionConcurrentPublicationAndRetryRelease(t *testing.T) {
	a := controller(t, "duplicates", testPolicy()).OriginAccount("queue", 2)
	defer a.Close()
	first := takePublication(t, a, "id", "http://a.test", true)
	second := takePublication(t, a, "id", "http://a.test", true)
	first()
	require.EqualValues(t, 1, a.Metrics()["origin_outstanding"])
	second()
	require.Zero(t, a.Metrics()["origin_outstanding"])
	old := takePublication(t, a, "id", "http://a.test", true)
	a.Observe("id", "", "completed")
	newer := takePublication(t, a, "id", "http://a.test", true)
	old()
	require.EqualValues(t, 1, a.Metrics()["origin_outstanding"])
	a.Observe("id", "http://a.test", "pending")
	newer()
	ra, ok := a.TryLease("id", "http://a.test")
	require.True(t, ok)
	a.Observe("id", "http://a.test", "pending")
	_, ok = a.TryLease("id", "http://a.test")
	require.False(t, ok, "pending commit must not release an in-progress lease handshake")
	ra()
	rb, ok := a.TryLease("id", "http://a.test")
	require.True(t, ok)
	ra()
	require.EqualValues(t, 1, a.Metrics()["origin_executing"])
	rb()
	require.Zero(t, a.Metrics()["origin_executing"])
}

func TestOriginAdmissionReadyExcludesSaturatedOrigins(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "ready-a", testPolicy(), b).OriginAccount("queue", 16)
	defer a.Close()
	c := controller(t, "ready-b", testPolicy(), b).OriginAccount("queue", 16)
	defer c.Close()
	for _, id := range []string{"a", "b", "c"} {
		a.Observe(id, "http://busy.test", "pending")
	}
	a.Observe("other", "http://ready.test", "pending")
	require.EqualValues(t, 3, a.Metrics()["admission_ready"])
	c.Observe("shared-a", "http://busy.test", "pending")
	c.Observe("shared-b", "http://busy.test", "pending")
	one, ok := c.TryLease("shared-a", "http://busy.test")
	require.True(t, ok)
	defer one()
	two, ok := c.TryLease("shared-b", "http://busy.test")
	require.True(t, ok)
	defer two()
	require.EqualValues(t, 1, a.Metrics()["admission_ready"])
	require.EqualValues(t, 1, a.Occupancy(), "another crawl occupying this host must not suppress unrelated refills")
	require.NoError(t, b.SetLimits(ExecutionLimits{Concurrency: 8, HostConcurrency: 1}))
	require.EqualValues(t, 1, a.Metrics()["admission_ready"])
	require.EqualValues(t, 1, a.Occupancy(), "another crawl occupying this host must not suppress unrelated refills")
}

func TestOriginRefillStillEnforcesPhysicalHardLimit(t *testing.T) {
	p := testPolicy()
	p.Mode = "fixed"
	p.Concurrency = 8
	p.Maximum = 8
	p.QueueHardLimit = 32
	p.RefillBatch = 16
	c := controller(t, "physical-hard", p)
	n, _, _, _ := c.DispatchQueueBounds(2, 31)
	require.Equal(t, 1, n)
	n, _, _, reason := c.DispatchQueueBounds(2, 32)
	require.Zero(t, n)
	require.Equal(t, "fetch queue hard limit", reason)
}

func TestPausedOriginQueueDoesNotBlockAnotherCrawl(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "pause-owner", testPolicy(), b).OriginAccount("queue", 16)
	defer a.Close()
	c := controller(t, "active-owner", testPolicy(), b).OriginAccount("queue", 16)
	defer c.Close()
	a.Observe("one", "http://same.test", "pending")
	a.Observe("two", "http://same.test", "pending")
	a.SetPaused(true)
	require.True(t, c.PublicationReady("other", "http://same.test"), "paused queue prevents unrelated crawl publication")
}

func TestPausedOriginCreditsKeepInFlightOwnershipAndResumeDebt(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 2})
	a := controller(t, "pause-inflight", testPolicy(), b).OriginAccount("queue", 16)
	defer a.Close()
	c := controller(t, "pause-other", testPolicy(), b).OriginAccount("queue", 16)
	defer c.Close()
	a.Observe("one", "http://same.test", "pending")
	a.Observe("two", "http://same.test", "pending")
	one, ok := a.TryLease("one", "http://same.test")
	require.True(t, ok)
	a.SetPaused(true)
	require.EqualValues(t, 0, a.Metrics()["admission_ready"])
	require.EqualValues(t, 1, a.Occupancy())
	claim := takePublication(t, c, "other", "http://same.test", true)
	c.Observe("other", "http://same.test", "pending")
	claim()
	other, ok := c.TryLease("other", "http://same.test")
	require.True(t, ok)
	takePublication(t, c, "excess", "http://same.test", false)
	a.SetPaused(false)
	takePublication(t, c, "excess", "http://same.test", false)
	a.Observe("one", "", "completed")
	one()
	c.Observe("other", "", "completed")
	other()
	a.SetPaused(true)
	require.True(t, c.PublicationReady("next", "http://same.test"))
	a.Close()
	c.Close()
	require.Empty(t, b.originCounts)
}

func TestOriginAdmissionAggregatesLocalLimitAcrossQueuesInOneCrawl(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 8})
	crawl := controller(t, "two-queues", testPolicy(), b)
	one := crawl.OriginAccount("one", 1)
	defer one.Close()
	two := crawl.OriginAccount("two", 1)
	defer two.Close()
	one.Observe("first", "http://same.test", "pending")
	require.False(t, two.PublicationReady("second", "http://same.test"), "both queues use the same crawl-local host ceiling")
	// Legacy excess records remain recoverable, but cannot take another
	// execution slot while this crawl's origin capacity is already occupied.
	two.Observe("second", "http://same.test", "pending")
	release, ok := one.TryLease("first", "http://same.test")
	require.True(t, ok)
	defer release()
	_, ok = two.TryLease("second", "http://same.test")
	require.False(t, ok)
}

func TestSameCrawlQueuePauseAndResumePreserveAggregateCredits(t *testing.T) {
	b := NewBroker(ExecutionLimits{Concurrency: 8, HostConcurrency: 8})
	crawl := controller(t, "same-crawl-pause", testPolicy(), b)
	one := crawl.OriginAccount("one", 1)
	two := crawl.OriginAccount("two", 1)
	defer one.Close()
	defer two.Close()
	one.Observe("first", "http://same.test", "pending")
	one.SetPaused(true)
	release := takePublication(t, two, "second", "http://same.test", true)
	two.Observe("second", "http://same.test", "pending")
	release()
	leased, ok := two.TryLease("second", "http://same.test")
	require.True(t, ok)
	one.SetPaused(false)
	_, ok = one.TryLease("first", "http://same.test")
	require.False(t, ok)
	require.EqualValues(t, 0, one.Occupancy())
	two.Observe("second", "", "completed")
	leased()
	first, ok := one.TryLease("first", "http://same.test")
	require.True(t, ok)
	one.SetPaused(true)
	require.False(t, two.PublicationReady("third", "http://same.test"), "in-flight ownership survives pause")
	one.Observe("first", "", "completed")
	first()
	require.True(t, two.PublicationReady("third", "http://same.test"))
	one.Close()
	two.Close()
	require.Empty(t, crawl.originLocal)
	require.Empty(t, b.originCounts)
}
