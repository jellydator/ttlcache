package ttlcache

import (
	"container/list"
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"golang.org/x/sync/singleflight"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func Test_New(t *testing.T) {
	c := New[string, string](
		WithTTL[string, string](time.Hour),
		WithCapacity[string, string](1),
	)
	require.NotNil(t, c)
	assert.NotNil(t, c.stopCh)
	assert.NotNil(t, c.items.values)
	assert.NotNil(t, c.items.lru)
	assert.NotNil(t, c.items.expQueue)
	assert.NotNil(t, c.items.timerCh)
	assert.NotNil(t, c.events.insertion.fns)
	assert.NotNil(t, c.events.update.fns)
	assert.NotNil(t, c.events.eviction.fns)
	assert.Equal(t, time.Hour, c.options.ttl)
	assert.Equal(t, uint64(1), c.options.capacity)
}

func Test_Cache_updateExpirations(t *testing.T) {
	oldExp, newExp := time.Now().Add(time.Hour), time.Now().Add(time.Minute)

	cc := map[string]struct {
		TimerChValue time.Duration
		Fresh        bool
		EmptyQueue   bool
		SingleItem   bool
		OldExpiresAt time.Time
		NewExpiresAt time.Time
		Result       time.Duration
	}{
		"Update with fresh item and zero new and non zero old expiresAt fields": {
			Fresh:        true,
			OldExpiresAt: oldExp,
		},
		"Update with non fresh item and zero new and non zero old expiresAt fields": {
			OldExpiresAt: oldExp,
		},
		"Update with fresh item and matching new and old expiresAt fields": {
			Fresh:        true,
			OldExpiresAt: oldExp,
			NewExpiresAt: oldExp,
		},
		"Update with non fresh item and matching new and old expiresAt fields": {
			OldExpiresAt: oldExp,
			NewExpiresAt: oldExp,
		},
		"Update with non zero new expiresAt field and empty queue": {
			Fresh:        true,
			EmptyQueue:   true,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with fresh item and non zero new and zero old expiresAt fields": {
			Fresh:        true,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with non fresh item and non zero new and zero old expiresAt fields": {
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with fresh item and non zero new and old expiresAt fields": {
			Fresh:        true,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with non fresh item and non zero new and old expiresAt fields": {
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with full timerCh (lesser value), fresh item and non zero new and old expiresAt fields": {
			TimerChValue: time.Second,
			Fresh:        true,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Second,
		},
		"Update with full timerCh (lesser value), non fresh item and non zero new and old expiresAt fields": {
			TimerChValue: time.Second,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Second,
		},
		"Update with full timerCh (greater value), fresh item and non zero new and old expiresAt fields": {
			TimerChValue: time.Hour,
			Fresh:        true,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with full timerCh (greater value), non fresh item and non zero new and old expiresAt fields": {
			TimerChValue: time.Hour,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
		"Update with non fresh item, single item in queue and shortened expiresAt field": {
			SingleItem:   true,
			OldExpiresAt: oldExp,
			NewExpiresAt: newExp,
			Result:       time.Until(newExp),
		},
	}

	for cn, c := range cc {
		c := c

		t.Run(cn, func(t *testing.T) {
			t.Parallel()

			cache := prepCache(0, time.Hour)

			if c.TimerChValue > 0 {
				cache.items.timerCh <- c.TimerChValue
			}

			elem := &list.Element{
				Value: &Item[string, string]{
					expiresAt: c.NewExpiresAt,
				},
			}

			if !c.EmptyQueue {
				if !c.SingleItem {
					cache.items.expQueue.push(&list.Element{
						Value: &Item[string, string]{
							expiresAt: c.OldExpiresAt,
						},
					})
				}

				if !c.Fresh {
					elem = &list.Element{
						Value: &Item[string, string]{
							expiresAt: c.OldExpiresAt,
						},
					}
					cache.items.expQueue.push(elem)

					elem.Value.(*Item[string, string]).expiresAt = c.NewExpiresAt
				}
			}

			var oldExpiresAt time.Time
			if !c.EmptyQueue {
				oldExpiresAt = c.OldExpiresAt
			}
			cache.updateExpirations(c.Fresh, elem, oldExpiresAt)

			var res time.Duration

			select {
			case res = <-cache.items.timerCh:
			default:
			}

			assert.InDelta(t, c.Result, res, float64(time.Second))
		})
	}
}

func Test_Cache_set(t *testing.T) {
	const newKey, existingKey, evictedKey = "newKey123", "existingKey", "evicted"

	cc := map[string]struct {
		Capacity                  uint64
		MaxCost                   uint64
		Key                       string
		TTL                       time.Duration
		Metrics                   Metrics
		InsertCalled              bool
		UpdateCalled              bool
		ExpectedTimerNotification time.Duration
	}{
		"Set with existing key and custom TTL": {
			Key: existingKey,
			TTL: time.Minute,
			Metrics: Metrics{
				Updates: 1,
			},
			UpdateCalled: true,
		},
		"Set with existing key and NoTTL": {
			Key: existingKey,
			TTL: NoTTL,
			Metrics: Metrics{
				Updates: 1,
			},
			UpdateCalled: true,
		},
		"Set with existing key and DefaultTTL": {
			Key: existingKey,
			TTL: DefaultTTL,
			Metrics: Metrics{
				Updates: 1,
			},
			UpdateCalled: true,
		},
		"Set with existing key and PreviousOrDefaultTTL": {
			Key: existingKey,
			TTL: PreviousOrDefaultTTL,
			Metrics: Metrics{
				Updates: 1,
			},
			UpdateCalled: true,
		},
		"Set with new key and eviction caused by small capacity": {
			Capacity: 3,
			Key:      newKey,
			TTL:      DefaultTTL,
			Metrics: Metrics{
				Insertions: 1,
				Evictions:  1,
			},
			InsertCalled: true,
		},
		"Set with new key and no eviction caused by large capacity": {
			Capacity: 10,
			Key:      newKey,
			TTL:      DefaultTTL,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled: true,
		},
		"Set with new key and custom TTL": {
			Key: newKey,
			TTL: time.Minute,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled: true,
		},
		"Set with new key and NoTTL": {
			Key: newKey,
			TTL: NoTTL,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled: true,
		},
		"Set with new key and DefaultTTL": {
			Key: newKey,
			TTL: DefaultTTL,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled: true,
		},
		"Set with new key and PreviousOrDefaultTTL": {
			Key: newKey,
			TTL: PreviousOrDefaultTTL,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled: true,
		},
		"Set with existing key and eviction caused by exhausted cost": {
			MaxCost: 30,
			Key:     existingKey,
			TTL:     DefaultTTL,
			Metrics: Metrics{
				Insertions: 0,
				Updates:    1,
				Evictions:  1,
			},
			UpdateCalled: true,
		},
		"Set with existing key and no eviction": {
			MaxCost: 50,
			Key:     existingKey,
			TTL:     DefaultTTL,
			Metrics: Metrics{
				Insertions: 0,
				Updates:    1,
				Evictions:  0,
			},
			UpdateCalled: true,
		},
		"Set with new key and eviction caused by exhausted cost": {
			MaxCost: 40,
			Key:     newKey,
			TTL:     DefaultTTL,
			Metrics: Metrics{
				Insertions: 1,
				Evictions:  1,
			},
		},
		"Set with existing key and shortened TTL": {
			Key: existingKey,
			TTL: time.Minute,
			Metrics: Metrics{
				Updates: 1,
			},
			UpdateCalled:              true,
			ExpectedTimerNotification: time.Minute,
		},
		"Set with new key and shortened TTL": {
			Key: newKey,
			TTL: time.Minute,
			Metrics: Metrics{
				Insertions: 1,
			},
			InsertCalled:              true,
			ExpectedTimerNotification: time.Minute,
		},
	}

	for cn, c := range cc {
		c := c

		t.Run(cn, func(t *testing.T) {
			t.Parallel()

			var (
				insertFnsCalls   int
				updateFnsCalls   int
				evictionFnsCalls int
			)

			// calculated based on how addToCache sets ttl
			existingKeyTTL := time.Hour + time.Minute

			cache := prepCache(c.MaxCost, time.Hour, evictedKey, existingKey, "test3")
			cache.options.capacity = c.Capacity
			cache.options.ttl = time.Minute * 20
			cache.events.insertion.fns[1] = func(item *Item[string, string]) {
				assert.Equal(t, newKey, item.key)
				insertFnsCalls++
			}
			cache.events.update.fns[1] = func(item *Item[string, string]) {
				assert.Equal(t, existingKey, item.key)
				updateFnsCalls++
			}
			cache.events.insertion.fns[2] = cache.events.insertion.fns[1]
			cache.events.update.fns[2] = cache.events.update.fns[1]
			cache.events.eviction.fns[1] = func(r EvictionReason, item *Item[string, string]) {
				if c.MaxCost != 0 {
					assert.Equal(t, EvictionReasonMaxCostExceeded, r)
				} else {
					assert.Equal(t, EvictionReasonCapacityReached, r)
				}

				assert.Equal(t, evictedKey, item.key)
				evictionFnsCalls++
			}
			cache.events.eviction.fns[2] = cache.events.eviction.fns[1]

			total := 3 - int(c.Metrics.Evictions) + int(c.Metrics.Insertions)

			item := cache.set(c.Key, "value123", c.TTL)

			if c.InsertCalled {
				assert.Equal(t, 2, insertFnsCalls)

				if c.Capacity > 0 && c.Capacity < 4 {
					assert.Equal(t, 2, evictionFnsCalls)
				}
			}

			if c.UpdateCalled {
				assert.Equal(t, 2, updateFnsCalls)
			}

			assert.Same(t, cache.items.values[c.Key].Value.(*Item[string, string]), item)
			assert.Len(t, cache.items.values, total)
			assert.Equal(t, c.Key, item.key)
			assert.Equal(t, "value123", item.value)
			assert.Equal(t, c.Key, cache.items.lru.Front().Value.(*Item[string, string]).key)
			assert.Equal(t, c.Metrics, cache.metrics)

			if c.Capacity > 0 && c.Capacity < 4 {
				assert.NotEqual(t, evictedKey, cache.items.lru.Back().Value.(*Item[string, string]).key)
			}

			switch {
			case c.TTL == DefaultTTL:
				assert.Equal(t, cache.options.ttl, item.ttl)
				assert.WithinDuration(t, time.Now(), item.expiresAt, cache.options.ttl)
				assert.Equal(t, c.Key, cache.items.expQueue[0].Value.(*Item[string, string]).key)
			case c.TTL > DefaultTTL:
				assert.Equal(t, c.TTL, item.ttl)
				assert.WithinDuration(t, time.Now(), item.expiresAt, c.TTL)
				assert.Equal(t, c.Key, cache.items.expQueue[0].Value.(*Item[string, string]).key)
			case c.TTL == PreviousOrDefaultTTL:
				expectedTTL := cache.options.ttl
				if c.Key == existingKey {
					expectedTTL = existingKeyTTL
				}
				assert.Equal(t, expectedTTL, item.ttl)
				assert.WithinDuration(t, time.Now(), item.expiresAt, expectedTTL)
			default:
				assert.Equal(t, c.TTL, item.ttl)
				assert.Zero(t, item.expiresAt)
				assert.NotEqual(t, c.Key, cache.items.expQueue[0].Value.(*Item[string, string]).key)
			}

			if c.ExpectedTimerNotification > 0 {
				var res time.Duration
				select {
				case res = <-cache.items.timerCh:
				default:
					t.Fatal("expected timer notification but channel was empty")
				}
				assert.InDelta(t, c.ExpectedTimerNotification, res, float64(time.Second))
			}
		})
	}

	// finally, test proper expiration queue handling on expired item update.
	// recreate situation when expired item gets updated
	// and not auto-cleaned up yet.
	c := New[string, struct{}](
		WithDisableTouchOnHit[string, struct{}](),
	)

	// insert an item and let it expire
	c.Set("test", struct{}{}, 1)
	time.Sleep(50 * time.Millisecond)

	// update the expired item; its new TTL must outlast the sleep below by
	// far, or a slow scheduler lets it expire for real before cl() runs
	updatedItem := c.Set("test", struct{}{}, time.Second)

	// eviction should not happen as we prolonged element
	cl := c.OnEviction(func(_ context.Context, _ EvictionReason, item *Item[string, struct{}]) {
		t.Errorf("eviction happened even though item has not expired yet: key=%s, evicted item expiresAt=%s, updated item expiresAt=%s, now=%s",
			item.Key(),
			item.ExpiresAt().String(),
			updatedItem.ExpiresAt().String(),
			time.Now().String())
	})
	// start of automatic cleanup process is delayed to allow update win the race
	// and update expired before its removal
	go c.Start()

	time.Sleep(90 * time.Millisecond)
	cl()
	c.Stop()
}

func Test_Cache_get(t *testing.T) {
	const existingKey, notFoundKey, expiredKey = "existing", "notfound", "expired"

	cc := map[string]struct {
		Key                       string
		Touch                     bool
		TTL                       time.Duration
		AddExpiredKey             bool
		ExpectedTimerNotification time.Duration
	}{
		"Retrieval of non-existent item": {
			Key: notFoundKey,
		},
		"Retrieval of expired item": {
			Key:           expiredKey,
			AddExpiredKey: true,
		},
		"Retrieval of existing item without update": {
			Key: existingKey,
		},
		"Retrieval of existing item with touch and non zero TTL": {
			Key:   existingKey,
			Touch: true,
			TTL:   time.Hour * 30,
		},
		"Retrieval of existing item with touch and zero TTL": {
			Key:   existingKey,
			Touch: true,
		},
		"Retrieval of existing item with touch and shortened TTL": {
			Key:                       existingKey,
			Touch:                     true,
			TTL:                       time.Millisecond,
			ExpectedTimerNotification: time.Millisecond,
		},
	}

	for cn, c := range cc {
		c := c

		t.Run(cn, func(t *testing.T) {
			t.Parallel()

			cache := prepCache(0, time.Hour, existingKey, "test2", "test3")
			if c.AddExpiredKey {
				addExpiredCacheItems(cache, expiredKey)
				time.Sleep(time.Millisecond) // force expiration
			}

			oldItem := cache.items.values[existingKey].Value.(*Item[string, string])
			oldQueueIndex := oldItem.queueIndex
			oldExpiresAt := oldItem.expiresAt

			oldItem.ttl = c.TTL

			elem := cache.get(c.Key, c.Touch, false)

			if c.Key == notFoundKey {
				assert.Nil(t, elem)
				return
			}

			if c.Key == expiredKey {
				assert.True(t, time.Now().After(cache.items.values[expiredKey].Value.(*Item[string, string]).expiresAt))
				assert.Nil(t, elem)
				return
			}

			require.NotNil(t, elem)
			item := elem.Value.(*Item[string, string])

			if c.Touch && c.TTL > 0 {
				if item.expiresAt.Before(oldExpiresAt) {
					assert.Equal(t, oldQueueIndex, item.queueIndex)
				} else {
					assert.True(t, item.expiresAt.After(oldExpiresAt))
					assert.NotEqual(t, oldQueueIndex, item.queueIndex)
				}
			} else {
				assert.True(t, item.expiresAt.Equal(oldExpiresAt))
				assert.Equal(t, oldQueueIndex, item.queueIndex)
			}

			select {
			case res := <-cache.items.timerCh:
				if c.ExpectedTimerNotification == 0 {
					t.Fatalf("unexpected timer notification: %v", res)
				}
				assert.InDelta(t, c.ExpectedTimerNotification, res, float64(time.Second))
			default:
				if c.ExpectedTimerNotification > 0 {
					t.Fatal("expected timer notification but channel was empty")
				}
			}

			assert.Equal(t, c.Key, cache.items.lru.Front().Value.(*Item[string, string]).key)
		})
	}
}

func Test_Cache_evict(t *testing.T) {
	cc := map[string]struct {
		MaxCost uint64
	} {
		"evict without MaxCost": {
			MaxCost: 0,
		},
		"evict with MaxCost": {
			MaxCost: 5,
		},
	};

	for cn, c := range cc {
		t.Run(cn, func(t *testing.T) {
			var (
				key1FnsCalls int
				key2FnsCalls int
				key3FnsCalls int
				key4FnsCalls int
			)

			cache := prepCache(c.MaxCost, time.Hour, "1", "2", "3", "4")
			cache.events.eviction.fns[1] = func(r EvictionReason, item *Item[string, string]) {
				assert.Equal(t, EvictionReasonDeleted, r)
				switch item.key {
				case "1":
					key1FnsCalls++
				case "2":
					key2FnsCalls++
				case "3":
					key3FnsCalls++
				case "4":
					key4FnsCalls++
				}
			}
			cache.events.eviction.fns[2] = cache.events.eviction.fns[1]

			// delete only specified
			cache.evict(EvictionReasonDeleted, cache.items.lru.Back(), cache.items.lru.Back().Prev())

			assert.Equal(t, 2, key1FnsCalls)
			assert.Equal(t, 2, key2FnsCalls)
			assert.Zero(t, key3FnsCalls)
			assert.Zero(t, key4FnsCalls)
			assert.Len(t, cache.items.values, 2)
			assert.NotContains(t, cache.items.values, "1")
			assert.NotContains(t, cache.items.values, "2")
			assert.Equal(t, uint64(2), cache.metrics.Evictions)

			// delete all
			key1FnsCalls, key2FnsCalls = 0, 0
			cache.metrics.Evictions = 0

			cache.evict(EvictionReasonDeleted)

			assert.Zero(t, key1FnsCalls)
			assert.Zero(t, key2FnsCalls)
			assert.Equal(t, 2, key3FnsCalls)
			assert.Equal(t, 2, key4FnsCalls)
			assert.Empty(t, cache.items.values)
			assert.NotContains(t, cache.items.values, "3")
			assert.NotContains(t, cache.items.values, "4")
			assert.Equal(t, uint64(2), cache.metrics.Evictions)
			if c.MaxCost > 0 {
				assert.Zero(t, cache.cost)
			}
		})
	}
}

func Test_Cache_Set(t *testing.T) {
	cache := prepCache(0, time.Hour, "test1", "test2", "test3")
	item := cache.Set("hello", "value123", time.Minute)
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["hello"].Value)

	item = cache.Set("test1", "value123", time.Minute)
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["test1"].Value)
}

func Test_Cache_Get(t *testing.T) {
	const notFoundKey, foundKey = "notfound", "test1"
	cc := map[string]struct {
		Key                         string
		DefaultOptions              options[string, string]
		CallOptions                 []Option[string, string]
		Metrics                     Metrics
		Result                      *Item[string, string]
		ExpectedNumberOfAllocations int
	}{
		"Get without loader when item is not found": {
			Key: notFoundKey,
			Metrics: Metrics{
				Misses: 1,
			},
		},
		"Get with default loader that returns non nil value when item is not found": {
			Key: notFoundKey,
			DefaultOptions: options[string, string]{
				loader: LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return &Item[string, string]{key: "test"}
				}),
			},
			Metrics: Metrics{
				Misses: 1,
			},
			Result:                      &Item[string, string]{key: "test"},
			ExpectedNumberOfAllocations: 1, // The loader function returns a heap allocated item. If this item was pre-allocated, the number of allocations would be 0.
		},
		"Get with default loader that returns nil value when item is not found": {
			Key: notFoundKey,
			DefaultOptions: options[string, string]{
				loader: LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return nil
				}),
			},
			Metrics: Metrics{
				Misses: 1,
			},
		},
		"Get with call loader that returns non nil value when item is not found": {
			Key: notFoundKey,
			DefaultOptions: options[string, string]{
				loader: LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return &Item[string, string]{key: "test"}
				}),
			},
			CallOptions: []Option[string, string]{
				WithLoader[string, string](LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return &Item[string, string]{key: "hello"}
				})),
			},
			Metrics: Metrics{
				Misses: 1,
			},
			Result:                      &Item[string, string]{key: "hello"},
			ExpectedNumberOfAllocations: 1, // The loader function returns a heap allocated item. If this item was pre-allocated, the number of allocations would be 0.
		},
		"Get with call loader that returns nil value when item is not found": {
			Key: notFoundKey,
			DefaultOptions: options[string, string]{
				loader: LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return &Item[string, string]{key: "test"}
				}),
			},
			CallOptions: []Option[string, string]{
				WithLoader[string, string](LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
					return nil
				})),
			},
			Metrics: Metrics{
				Misses: 1,
			},
		},
		"Get when TTL extension is disabled by default and item is found": {
			Key: foundKey,
			DefaultOptions: options[string, string]{
				disableTouchOnHit: true,
			},
			Metrics: Metrics{
				Hits: 1,
			},
		},
		"Get when TTL extension is disabled and item is found": {
			Key: foundKey,
			CallOptions: []Option[string, string]{
				WithDisableTouchOnHit[string, string](),
			},
			Metrics: Metrics{
				Hits: 1,
			},
		},
		"Get when item is found": {
			Key: foundKey,
			Metrics: Metrics{
				Hits: 1,
			},
		},
	}

	for cn, c := range cc {
		t.Run(cn, func(t *testing.T) {
			cache := prepCache(0, time.Minute, foundKey, "test2", "test3")
			oldExpiresAt := cache.items.values[foundKey].Value.(*Item[string, string]).expiresAt
			cache.options = c.DefaultOptions

			var res *Item[string, string]
			assert.Equal(t, c.ExpectedNumberOfAllocations, allocsPerSingleRun(func() {
				res = cache.Get(c.Key, c.CallOptions...)
			}))

			if c.Key == foundKey {
				c.Result = cache.items.values[foundKey].Value.(*Item[string, string])
				assert.Equal(t, foundKey, cache.items.lru.Front().Value.(*Item[string, string]).key)
			}

			assert.Equal(t, c.Metrics, cache.metrics)

			if !assert.Equal(t, c.Result, res) || res == nil || res.ttl == 0 {
				return
			}

			c.DefaultOptions = applyOptions(c.DefaultOptions, c.CallOptions...)

			if c.DefaultOptions.disableTouchOnHit {
				assert.Equal(t, oldExpiresAt, res.expiresAt)
				return
			}

			assert.True(t, oldExpiresAt.Before(res.expiresAt))
			assert.WithinDuration(t, time.Now(), res.expiresAt, res.ttl)
		})
	}
}

func Test_Cache_Delete(t *testing.T) {
	var fnsCalls int

	cache := prepCache(0, time.Hour, "1", "2", "3", "4")
	cache.events.eviction.fns[1] = func(r EvictionReason, item *Item[string, string]) {
		assert.Equal(t, EvictionReasonDeleted, r)
		fnsCalls++
	}
	cache.events.eviction.fns[2] = cache.events.eviction.fns[1]

	// not found
	cache.Delete("1234")
	assert.Zero(t, fnsCalls)
	assert.Len(t, cache.items.values, 4)

	// success
	cache.Delete("1")
	assert.Equal(t, 2, fnsCalls)
	assert.Len(t, cache.items.values, 3)
	assert.NotContains(t, cache.items.values, "1")
}

func Test_Cache_Has(t *testing.T) {
	cache := prepCache(0, time.Hour, "1")
	addExpiredCacheItems(cache, "2")

	assert.True(t, cache.Has("1"))
	assert.False(t, cache.Has("2"))
	assert.False(t, cache.Has("3"))
}

func Test_Cache_GetOrSet(t *testing.T) {
	cache := prepCache(0, time.Hour)
	item, retrieved := cache.GetOrSet("test", "1", WithTTL[string, string](time.Minute))
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["test"].Value)
	assert.False(t, retrieved)

	item, retrieved = cache.GetOrSet("test", "1", WithTTL[string, string](time.Minute))
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["test"].Value)
	assert.True(t, retrieved)

	item, retrieved = cache.GetOrSet("test2", "1", WithTTL[string, string](time.Microsecond))
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["test2"].Value)
	assert.False(t, retrieved)

	time.Sleep(time.Millisecond)
	item, retrieved = cache.GetOrSet("test2", "2", WithTTL[string, string](time.Minute))
	require.NotNil(t, item)
	assert.Same(t, item, cache.items.values["test2"].Value)
	assert.False(t, retrieved)
}

func Test_Cache_GetOrSetFunc(t *testing.T) {
	cc := map[string]struct {
		Run func(t *testing.T)
	}{
		"GetOrSetFunc creates missing items and retrieves existing ones": {
			Run: func(t *testing.T) {
				cache := prepCache(0, time.Hour)
				item, retrieved := cache.GetOrSetFunc("test", func() string {
					return "1"
				}, WithTTL[string, string](time.Minute))
				require.NotNil(t, item)
				assert.Same(t, item, cache.items.values["test"].Value)
				assert.False(t, retrieved)

				item, retrieved = cache.GetOrSetFunc("test", func() string {
					return "1"
				}, WithTTL[string, string](time.Minute))
				require.NotNil(t, item)
				assert.Same(t, item, cache.items.values["test"].Value)
				assert.True(t, retrieved)

				item, retrieved = cache.GetOrSetFunc("test2", func() string {
					return "1"
				}, WithTTL[string, string](time.Microsecond))
				require.NotNil(t, item)
				assert.Same(t, item, cache.items.values["test2"].Value)
				assert.False(t, retrieved)

				time.Sleep(time.Millisecond)
				item, retrieved = cache.GetOrSetFunc("test2", func() string {
					return "2"
				}, WithTTL[string, string](time.Minute))
				require.NotNil(t, item)
				assert.Same(t, item, cache.items.values["test2"].Value)
				assert.False(t, retrieved)
			},
		},
		"GetOrSetFunc with a value function that uses the same cache": {
			Run: func(t *testing.T) {
				cache := New[string, string]()
				cache.Set("existing", "from cache", NoTTL)

				done := make(chan *Item[string, string], 1)
				go func() {
					item, _ := cache.GetOrSetFunc("new", func() string {
						// reading and writing the same cache from the value
						// function must not deadlock
						cache.Set("other", "x", NoTTL)
						return cache.Get("existing").Value()
					})
					done <- item
				}()

				select {
				case item := <-done:
					require.NotNil(t, item)
					assert.Equal(t, "from cache", item.Value())
					assert.Equal(t, "from cache", cache.Get("new").Value())
				case <-time.After(5 * time.Second):
					t.Fatal("GetOrSetFunc deadlocked when its value function used the cache")
				}
			},
		},
		"GetOrSetFunc with concurrent calls for the same key": {
			Run: func(t *testing.T) {
				cache := New[string, string]()

				var (
					calls   atomic.Int32
					created atomic.Int32
					release = make(chan struct{})
					wg      sync.WaitGroup
				)

				const callers = 20
				results := make([]*Item[string, string], callers)

				for i := 0; i < callers; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						item, found := cache.GetOrSetFunc("key", func() string {
							calls.Add(1)
							<-release
							return "value"
						})
						if !found {
							created.Add(1)
						}
						results[i] = item
					}(i)
				}

				// let every caller reach GetOrSetFunc before the value is ready
				time.Sleep(50 * time.Millisecond)
				close(release)
				wg.Wait()

				assert.Equal(t, int32(1), calls.Load())
				assert.Equal(t, int32(1), created.Load())
				for _, item := range results {
					require.NotNil(t, item)
					assert.Equal(t, "value", item.Value())
				}
			},
		},
		"GetOrSetFunc keeps a value Set while its value function runs": {
			Run: func(t *testing.T) {
				cache := New[string, string]()

				started := make(chan struct{})
				release := make(chan struct{})

				type result struct {
					item  *Item[string, string]
					found bool
				}
				done := make(chan result, 1)

				go func() {
					item, found := cache.GetOrSetFunc("key", func() string {
						close(started)
						<-release
						return "stale"
					})
					done <- result{item, found}
				}()

				<-started
				cache.Set("key", "newer", NoTTL)
				close(release)

				select {
				case res := <-done:
					require.NotNil(t, res.item)
					assert.True(t, res.found)
					assert.Equal(t, "newer", res.item.Value())
					assert.Equal(t, "newer", cache.Get("key").Value())
				case <-time.After(5 * time.Second):
					t.Fatal("GetOrSetFunc did not return")
				}
			},
		},
		"GetOrSetFunc nested for the same key after the value function Set it": {
			Run: func(t *testing.T) {
				cache := New[string, string]()

				type result struct {
					item  *Item[string, string]
					found bool
				}
				done := make(chan result, 1)

				go func() {
					item, found := cache.GetOrSetFunc("key", func() string {
						cache.Set("key", "inner", NoTTL)

						// the key exists now, so this must return it
						// instead of waiting for the outer call
						inner, _ := cache.GetOrSetFunc("key", func() string {
							return "nested"
						})

						return inner.Value()
					})
					done <- result{item, found}
				}()

				select {
				case res := <-done:
					require.NotNil(t, res.item)
					assert.True(t, res.found)
					assert.Equal(t, "inner", res.item.Value())
					assert.Equal(t, "inner", cache.Get("key").Value())
				case <-time.After(5 * time.Second):
					t.Fatal("nested GetOrSetFunc waited for its own outer call")
				}
			},
		},
		"GetOrSetFunc while a short-lived value written by the value function expires": {
			Run: func(t *testing.T) {
				// a value written during fn can expire at any moment; a
				// call that misses it must wait for fn instead of starting
				// a second value function for the same key
				for i := 0; i < 2000; i++ {
					cache := New[string, string]()

					var running, overlapped atomic.Bool
					written := make(chan struct{})
					done := make(chan struct{})

					go func() {
						defer close(done)
						cache.GetOrSetFunc("key", func() string {
							running.Store(true)
							defer running.Store(false)

							cache.Set("key", "short", time.Microsecond+time.Duration(i)*time.Nanosecond)
							close(written)
							time.Sleep(50 * time.Microsecond)

							return "first"
						})
					}()

					<-written
					for j := 0; j < 20; j++ {
						cache.GetOrSetFunc("key", func() string {
							if running.Load() {
								overlapped.Store(true)
							}

							return "second"
						})
					}
					<-done

					if overlapped.Load() {
						t.Fatalf("a second value function ran while the first was running (iteration %d)", i)
					}
				}
			},
		},
		"GetOrSetFunc metrics with a waiting call": {
			Run: func(t *testing.T) {
				// only the call that runs the value function is a miss;
				// a call that waits for it and then gets the value is a hit
				cache := New[string, string]()

				started := make(chan struct{})
				release := make(chan struct{})
				created := make(chan struct{})

				go func() {
					defer close(created)
					cache.GetOrSetFunc("key", func() string {
						close(started)
						<-release

						return "value"
					})
				}()

				<-started

				waited := make(chan *Item[string, string])
				go func() {
					item, _ := cache.GetOrSetFunc("key", func() string {
						return "unused"
					})
					waited <- item
				}()

				time.Sleep(50 * time.Millisecond) // let the second call start waiting
				close(release)
				<-created

				item := <-waited
				require.NotNil(t, item)
				assert.Equal(t, "value", item.Value())
				assert.Equal(t, Metrics{Insertions: 1, Hits: 1, Misses: 1}, cache.Metrics())
			},
		},
		"GetOrSetFunc after a value function panicked": {
			Run: func(t *testing.T) {
				cache := New[string, string]()

				assert.Panics(t, func() {
					cache.GetOrSetFunc("key", func() string {
						panic("boom")
					})
				})

				done := make(chan *Item[string, string], 1)
				go func() {
					item, _ := cache.GetOrSetFunc("key", func() string {
						return "ok"
					})
					done <- item
				}()

				select {
				case item := <-done:
					require.NotNil(t, item)
					assert.Equal(t, "ok", item.Value())
				case <-time.After(5 * time.Second):
					t.Fatal("GetOrSetFunc hung after an earlier value function panicked")
				}
			},
		},
	}

	for cn, c := range cc {
		c := c

		t.Run(cn, func(t *testing.T) {
			t.Parallel()

			c.Run(t)
		})
	}
}

func Test_Cache_GetAndDelete(t *testing.T) {
	cache := prepCache(0, time.Hour, "test1", "test2", "test3")
	listItem := cache.items.lru.Front()
	require.NotNil(t, listItem)
	assert.Same(t, listItem, cache.items.values["test3"])

	item, present := cache.GetAndDelete("test3")
	require.NotNil(t, item)
	assert.Nil(t, cache.items.values["test3"])
	assert.True(t, present)

	item, present = cache.GetAndDelete("test3")
	require.Nil(t, item)
	assert.Nil(t, cache.items.values["test3"])
	assert.False(t, present)

	loadedItem := &Item[string, string]{key: "test"}
	item, present = cache.GetAndDelete(
		"test3",
		WithLoader[string, string](
			LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] { return loadedItem }),
		),
	)
	require.NotNil(t, item)
	assert.Nil(t, cache.items.values["test3"])
	assert.True(t, present)
	assert.Same(t, item, loadedItem)
}

func Test_Cache_DeleteAll(t *testing.T) {
	cc := map[string]struct {
		MaxCost uint64
	} {
		"DeleteAll without MaxCost": {
			MaxCost: 0,
		},
		"DeleteAll with MaxCost": {
			MaxCost: 5,
		},
	};

	for cn, c := range cc {
		t.Run(cn, func(t *testing.T) {
			var (
				key1FnsCalls int
				key2FnsCalls int
				key3FnsCalls int
				key4FnsCalls int
			)

			cache := prepCache(c.MaxCost, time.Hour, "1", "2", "3", "4")
			cache.events.eviction.fns[1] = func(r EvictionReason, item *Item[string, string]) {
				assert.Equal(t, EvictionReasonDeleted, r)
				switch item.key {
				case "1":
					key1FnsCalls++
				case "2":
					key2FnsCalls++
				case "3":
					key3FnsCalls++
				case "4":
					key4FnsCalls++
				}
			}
			cache.events.eviction.fns[2] = cache.events.eviction.fns[1]

			cache.DeleteAll()
			assert.Empty(t, cache.items.values)
			assert.Equal(t, 2, key1FnsCalls)
			assert.Equal(t, 2, key2FnsCalls)
			assert.Equal(t, 2, key3FnsCalls)
			assert.Equal(t, 2, key4FnsCalls)
			if c.MaxCost > 0 {
				assert.Zero(t, cache.cost)
			}
		})
	}
}

func Test_Cache_DeleteExpired(t *testing.T) {
	var (
		key1FnsCalls int
		key2FnsCalls int
	)

	cache := prepCache(0, time.Hour)
	cache.events.eviction.fns[1] = func(r EvictionReason, item *Item[string, string]) {
		assert.Equal(t, EvictionReasonExpired, r)
		switch item.key {
		case "5":
			key1FnsCalls++
		case "6":
			key2FnsCalls++
		}
	}
	cache.events.eviction.fns[2] = cache.events.eviction.fns[1]

	// one item
	addExpiredCacheItems(cache, "5")

	cache.DeleteExpired()
	assert.Empty(t, cache.items.values)
	assert.NotContains(t, cache.items.values, "5")
	assert.Equal(t, 2, key1FnsCalls)

	key1FnsCalls = 0

	// empty
	cache.DeleteExpired()
	assert.Empty(t, cache.items.values)

	// non empty
	addTTLCacheItems(cache, time.Hour, "1", "2", "3", "4")
	addExpiredCacheItems(cache, "5")
	addExpiredCacheItems(cache, "6") // we need multiple calls to avoid adding time.Minute to ttl
	time.Sleep(time.Millisecond)     // force expiration

	cache.DeleteExpired()
	assert.Len(t, cache.items.values, 4)
	assert.NotContains(t, cache.items.values, "5")
	assert.NotContains(t, cache.items.values, "6")
	assert.Equal(t, 2, key1FnsCalls)
	assert.Equal(t, 2, key2FnsCalls)
}

func Test_Cache_Touch(t *testing.T) {
	cache := prepCache(0, time.Hour, "1", "2")

	// NOTE: We must manually set expires at to a shorter period than
	// TTL so we can test the touch functionality.
	oldExpiresAt := time.Now().Add(time.Minute * 30)
	cache.items.values["1"].Value.(*Item[string, string]).expiresAt = oldExpiresAt

	cache.Touch("1")

	newExpiresAt := cache.items.values["1"].Value.(*Item[string, string]).expiresAt
	assert.True(t, newExpiresAt.After(oldExpiresAt))
	assert.Equal(t, "1", cache.items.lru.Front().Value.(*Item[string, string]).key)
}

func Test_Cache_Len(t *testing.T) {
	cache := prepCache(0, time.Hour)
	assert.Equal(t, 0, cache.Len())

	addTTLCacheItems(cache, time.Hour, "1")
	assert.Equal(t, 1, cache.Len())

	addExpiredCacheItems(cache, "2")
	assert.Equal(t, 1, cache.Len())

	addTTLCacheItems(cache, time.Hour, "3")
	for i := 4; i < 30; i++ {
		addExpiredCacheItems(cache, fmt.Sprint(i))
	}
	assert.Equal(t, 2, cache.Len())
}

func Test_Cache_Keys(t *testing.T) {
	cache := prepCache(0, time.Hour, "1", "2", "3")
	addExpiredCacheItems(cache, "4")
	assert.ElementsMatch(t, []string{"1", "2", "3"}, cache.Keys())
}

func Test_Cache_Items(t *testing.T) {
	cache := prepCache(0, time.Hour, "1", "2", "3")
	addExpiredCacheItems(cache, "4")
	items := cache.Items()
	require.Len(t, items, 3)

	require.Contains(t, items, "1")
	assert.Equal(t, "1", items["1"].key)
	require.Contains(t, items, "2")
	assert.Equal(t, "2", items["2"].key)
	require.Contains(t, items, "3")
	assert.Equal(t, "3", items["3"].key)
}

func Test_Cache_Range(t *testing.T) {
	c := prepCache(0, DefaultTTL, "1", "2", "3", "4", "5")
	addExpiredCacheItems(c, "6")
	var results []string

	c.Range(func(item *Item[string, string]) bool {
		results = append(results, item.Key())
		return item.Key() != "4"
	})

	assert.Equal(t, []string{"5", "4"}, results)

	results = nil

	c.Range(func(item *Item[string, string]) bool {
		results = append(results, item.Key())
		return true
	})

	assert.Equal(t, []string{"5", "4", "3", "2", "1"}, results)

	emptyCache := New[string, string]()
	assert.NotPanics(t, func() {
		emptyCache.Range(func(item *Item[string, string]) bool {
			return false
		})
	})

	deletedCache := New[string, string]()
	addTTLCacheItems(deletedCache, time.Minute, "6", "3", "4")
	assert.NotPanics(t, func() {
		deletedCache.Range(func(item *Item[string, string]) bool {
			deletedCache.DeleteAll()
			return true
		})
	})
}

func Test_Cache_RangeBackwards(t *testing.T) {
	c := prepCache(0, DefaultTTL)
	addExpiredCacheItems(c, "1")
	addTTLCacheItems(c, time.Hour, "2", "3", "4", "5")

	var results []string

	c.RangeBackwards(func(item *Item[string, string]) bool {
		results = append(results, item.Key())
		return item.Key() != "4"
	})

	assert.Equal(t, []string{"2", "3", "4"}, results)

	results = nil

	c.RangeBackwards(func(item *Item[string, string]) bool {
		results = append(results, item.Key())
		return true
	})

	assert.Equal(t, []string{"2", "3", "4", "5"}, results)

	emptyCache := New[string, string]()
	assert.NotPanics(t, func() {
		emptyCache.RangeBackwards(func(item *Item[string, string]) bool {
			return false
		})
	})

	deletedCache := New[string, string]()
	addTTLCacheItems(deletedCache, time.Minute, "6", "3", "4")
	assert.NotPanics(t, func() {
		deletedCache.RangeBackwards(func(item *Item[string, string]) bool {
			deletedCache.DeleteAll()
			return true
		})
	})
}

func Test_Cache_Metrics(t *testing.T) {
	cache := Cache[string, string]{
		metrics: Metrics{Evictions: 10},
	}

	assert.Equal(t, Metrics{Evictions: 10}, cache.Metrics())
}

func Test_Cache_Cost(t *testing.T) {
	cache := Cache[string, string]{
		cost: 10,
	}

	assert.Equal(t, uint64(10), cache.Cost())
}

func Test_Cache_Start(t *testing.T) {
	cache := prepCache(0, 0)
	cache.stopCh = make(chan struct{})

	addExpiredCacheItems(cache, "1")
	time.Sleep(time.Millisecond) // force expiration

	fn := func(r EvictionReason, _ *Item[string, string]) {
		go func() {
			assert.Equal(t, EvictionReasonExpired, r)

			cache.metricsMu.RLock()
			v := cache.metrics.Evictions
			cache.metricsMu.RUnlock()

			switch v {
			case 1:
				cache.items.mu.Lock()
				addExpiredCacheItems(cache, "2")
				cache.items.mu.Unlock()
				cache.options.ttl = time.Hour
				cache.items.timerCh <- time.Millisecond
			case 2:
				cache.items.mu.Lock()
				addTTLCacheItems(cache, time.Second, "3")
				addTTLCacheItems(cache, NoTTL, "4")
				cache.items.mu.Unlock()
				cache.items.timerCh <- time.Millisecond
			default:
				close(cache.stopCh)
			}
		}()
	}
	cache.events.eviction.fns[1] = fn

	cache.Start()

	cache.events.eviction.fns = make(map[uint64]func(EvictionReason, *Item[string, string]))
	cache.stopCh = make(chan struct{})
	cache.stopped = true

	go cache.Start()
	go cache.Start() // should be no-op

	assert.Eventually(t, func() bool {
		cache.stopMu.Lock()
		defer cache.stopMu.Unlock()
		return !cache.stopped
	}, time.Second, time.Millisecond*100)

	assert.NotPanics(t, cache.Stop)

}

func Test_Cache_Stop(t *testing.T) {
	cache := Cache[string, string]{
		stopCh:  make(chan struct{}, 1),
		stopped: true,
	}
	cache.Stop()
	assert.Len(t, cache.stopCh, 0)

	cache.stopped = false
	cache.Stop()
	assert.Len(t, cache.stopCh, 1)
}

func Test_Cache_IsStarted(t *testing.T) {
	cache := New[string, string](
		WithTTL[string, string](time.Hour))

	assert.False(t, cache.IsStarted())

	go cache.Start()
	assert.Eventually(t, cache.IsStarted, time.Second, time.Millisecond*100)

	cache.Stop()
	assert.False(t, cache.IsStarted())
}

func Test_Cache_OnInsertion(t *testing.T) {
	checkCh := make(chan struct{})
	resCh := make(chan struct{})
	cache := prepCache(0, time.Hour)
	del1 := cache.OnInsertion(func(_ context.Context, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})
	del2 := cache.OnInsertion(func(_ context.Context, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})

	require.Len(t, cache.events.insertion.fns, 2)
	assert.Equal(t, uint64(2), cache.events.insertion.nextID)

	cache.events.insertion.fns[0](nil)

	go func() {
		del1()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	require.Len(t, cache.events.insertion.fns, 1)
	assert.NotContains(t, cache.events.insertion.fns, uint64(0))
	assert.Contains(t, cache.events.insertion.fns, uint64(1))

	cache.events.insertion.fns[1](nil)

	go func() {
		del2()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	assert.Empty(t, cache.events.insertion.fns)
	assert.NotContains(t, cache.events.insertion.fns, uint64(1))
}

func Test_Cache_OnUpdate(t *testing.T) {
	checkCh := make(chan struct{})
	resCh := make(chan struct{})
	cache := prepCache(0, time.Hour)
	del1 := cache.OnUpdate(func(_ context.Context, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})
	del2 := cache.OnUpdate(func(_ context.Context, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})

	require.Len(t, cache.events.update.fns, 2)
	assert.Equal(t, uint64(2), cache.events.update.nextID)

	cache.events.update.fns[0](nil)

	go func() {
		del1()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	require.Len(t, cache.events.update.fns, 1)
	assert.NotContains(t, cache.events.update.fns, uint64(0))
	assert.Contains(t, cache.events.update.fns, uint64(1))

	cache.events.update.fns[1](nil)

	go func() {
		del2()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	assert.Empty(t, cache.events.update.fns)
	assert.NotContains(t, cache.events.update.fns, uint64(1))
}

func Test_Cache_OnEviction(t *testing.T) {
	checkCh := make(chan struct{})
	resCh := make(chan struct{})
	cache := prepCache(0, time.Hour)
	del1 := cache.OnEviction(func(_ context.Context, _ EvictionReason, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})
	del2 := cache.OnEviction(func(_ context.Context, _ EvictionReason, _ *Item[string, string]) {
		checkCh <- struct{}{}
	})

	require.Len(t, cache.events.eviction.fns, 2)
	assert.Equal(t, uint64(2), cache.events.eviction.nextID)

	cache.events.eviction.fns[0](0, nil)

	go func() {
		del1()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	require.Len(t, cache.events.eviction.fns, 1)
	assert.NotContains(t, cache.events.eviction.fns, uint64(0))
	assert.Contains(t, cache.events.eviction.fns, uint64(1))

	cache.events.eviction.fns[1](0, nil)

	go func() {
		del2()
		resCh <- struct{}{}
	}()
	assert.Never(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Millisecond*200, time.Millisecond*100)
	assert.Eventually(t, func() bool {
		select {
		case <-checkCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)
	assert.Eventually(t, func() bool {
		select {
		case <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*5, time.Millisecond*10)

	assert.Empty(t, cache.events.eviction.fns)
	assert.NotContains(t, cache.events.eviction.fns, uint64(1))
}

func Test_LoaderFunc_Load(t *testing.T) {
	var called bool

	fn := LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
		called = true
		return nil
	})

	assert.Nil(t, fn(nil, ""))
	assert.True(t, called)
}

func Test_NewSuppressedLoader(t *testing.T) {
	var called bool

	loader := LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
		called = true
		return nil
	})

	// uses the provided loader and group parameters
	group := &singleflight.Group{}

	sl := NewSuppressedLoader[string, string](loader, group)
	require.NotNil(t, sl)
	require.NotNil(t, sl.loader)

	sl.loader.Load(nil, "")

	assert.True(t, called)
	assert.Equal(t, group, sl.group)

	// uses the provided loader and automatically creates a new instance
	// of *singleflight.Group as nil parameter is passed
	called = false

	sl = NewSuppressedLoader[string, string](loader, nil)
	require.NotNil(t, sl)
	require.NotNil(t, sl.loader)

	sl.loader.Load(nil, "")

	assert.True(t, called)
	assert.NotNil(t, group, sl.group)
}

func Test_SuppressedLoader_Load(t *testing.T) {
	var (
		mu        sync.Mutex
		loadCalls int
		releaseCh = make(chan struct{})
		res       *Item[string, string]
	)

	l := SuppressedLoader[string, string]{
		loader: LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
			mu.Lock()
			loadCalls++
			mu.Unlock()

			<-releaseCh

			if res == nil {
				return nil
			}

			res1 := *res

			return &res1
		}),
		group: &singleflight.Group{},
	}

	var (
		wg           sync.WaitGroup
		item1, item2 *Item[string, string]
	)

	cache := prepCache(0, time.Hour)

	// nil result
	wg.Add(2)

	go func() {
		item1 = l.Load(cache, "test")
		wg.Done()
	}()

	go func() {
		item2 = l.Load(cache, "test")
		wg.Done()
	}()

	time.Sleep(time.Millisecond * 100) // wait for goroutines to halt
	releaseCh <- struct{}{}

	wg.Wait()
	require.Nil(t, item1)
	require.Nil(t, item2)
	assert.Equal(t, 1, loadCalls)

	// non nil result
	res = &Item[string, string]{key: "test"}
	loadCalls = 0
	wg.Add(2)

	go func() {
		item1 = l.Load(cache, "test")
		wg.Done()
	}()

	go func() {
		item2 = l.Load(cache, "test")
		wg.Done()
	}()

	time.Sleep(time.Millisecond * 100) // wait for goroutines to halt
	releaseCh <- struct{}{}

	wg.Wait()
	require.Same(t, item1, item2)
	assert.Equal(t, "test", item1.key)
	assert.Equal(t, 1, loadCalls)
}

func prepCache(maxCost uint64, ttl time.Duration, keys ...string) *Cache[string, string] {
	c := &Cache[string, string]{
		stopped: true,
	}
	c.options.ttl = ttl
	c.options.itemOpts = append(c.options.itemOpts,
		WithItemVersion[string, string](false))

	if maxCost != 0 {
		c.options.maxCost = maxCost
		c.options.itemOpts = append(c.options.itemOpts,
			WithItemCostFunc(func(item CostItem[string, string]) uint64 {
				return uint64(len(item.Value))
			}))
	}

	c.items.values = make(map[string]*list.Element)
	c.items.lru = list.New()
	c.items.expQueue = newExpirationQueue[string, string]()
	c.items.timerCh = make(chan time.Duration, 1)
	c.events.eviction.fns = make(map[uint64]func(EvictionReason, *Item[string, string]))
	c.events.insertion.fns = make(map[uint64]func(*Item[string, string]))
	c.events.update.fns = make(map[uint64]func(*Item[string, string]))

	addTTLCacheItems(c, ttl, keys...)

	return c
}

func addTTLCacheItems(c *Cache[string, string], ttl time.Duration, keys ...string) {
	addCacheItems(c, func(index int, key string) *Item[string, string] {
		return NewItemWithOpts(
			key,
			fmt.Sprint("value of", key),
			ttl+time.Duration(index)*time.Minute,
			c.options.itemOpts...,
		)
	}, keys...)
}

func addExpiredCacheItems(c *Cache[string, string], keys ...string) {
	addCacheItems(c, func(index int, key string) *Item[string, string] {
		item := NewItemWithOpts(
			key,
			fmt.Sprint("value of", key),
			time.Nanosecond, // expired immediately
			c.options.itemOpts...,
		)
		item.expiresAt = time.Now().Add(-time.Nanosecond)

		return item
	}, keys...)
}

func addCacheItems(c *Cache[string, string], itemFn func(index int, key string) *Item[string, string], keys ...string) {
	for i, key := range keys {
		item := itemFn(i, key)

		elem := c.items.lru.PushFront(item)
		c.items.values[key] = elem
		c.items.expQueue.push(elem)

		if c.options.maxCost != 0 {
			c.cost += item.cost
		}
	}
}

func allocsPerSingleRun(f func()) int {
	// Like testing.AllocsPerRun but safe to call while parallel tests are paused.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	var memstats runtime.MemStats
	runtime.ReadMemStats(&memstats)
	mallocs := memstats.Mallocs

	f()

	runtime.ReadMemStats(&memstats)
	return int(memstats.Mallocs - mallocs)
}

func Test_allocsPerSingleRun_withPausedParallelTest(t *testing.T) {
	t.Run("paused parallel sibling", func(t *testing.T) {
		t.Parallel()
	})

	var allocSink *int
	assert.Equal(t, 1, allocsPerSingleRun(func() {
		allocSink = new(int)
	}))
	runtime.KeepAlive(allocSink)
}
