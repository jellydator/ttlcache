package ttlcache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGetContextLoadsOutsideCacheLock(t *testing.T) {
	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "request")
	calls := 0
	loader := LoaderContextFunc[string, string](func(ctx context.Context, c *Cache[string, string], key string) (*Item[string, string], error) {
		calls++
		require.Equal(t, "request", ctx.Value(contextKey{}))
		return c.Set(key, "loaded", NoTTL), nil
	})
	c := New(WithLoaderContext(loader))

	item, err := c.GetContext(ctx, "key")
	require.NoError(t, err)
	require.NotNil(t, item)
	require.Equal(t, "loaded", item.Value())

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	hit, err := c.GetContext(canceled, "key")
	require.NoError(t, err)
	require.Same(t, item, hit)
	_, err = c.GetContext(canceled, "missing")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.Equal(t, uint64(1), c.Metrics().Hits)
	require.Equal(t, uint64(2), c.Metrics().Misses)
}

func TestGetContextPropagatesInFlightCancellation(t *testing.T) {
	entered := make(chan struct{})
	loader := LoaderContextFunc[string, string](func(ctx context.Context, _ *Cache[string, string], _ string) (*Item[string, string], error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	c := New(WithLoaderContext(loader))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := c.GetContext(ctx, "key")
		result <- err
	}()

	select {
	case <-entered:
		cancel()
	case <-ctx.Done():
		t.Fatal("loader did not start")
	}
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("loader did not receive cancellation")
	}
	require.False(t, c.Has("key"))
}

func TestGetContextLoaderOptions(t *testing.T) {
	wantErr := errors.New("backend unavailable")
	contextLoader := LoaderContextFunc[string, string](func(ctx context.Context, _ *Cache[string, string], _ string) (*Item[string, string], error) {
		require.Equal(t, context.Background(), ctx)
		return nil, wantErr
	})
	legacyItem := &Item[string, string]{key: "legacy"}
	legacyLoader := LoaderFunc[string, string](func(_ *Cache[string, string], _ string) *Item[string, string] {
		return legacyItem
	})
	c := New(WithLoaderContext(contextLoader))

	item, err := c.GetContext(context.Background(), "key")
	require.Nil(t, item)
	require.ErrorIs(t, err, wantErr)
	require.Nil(t, c.Get("key"))

	item, err = c.GetContext(context.Background(), "key", WithLoader(legacyLoader))
	require.NoError(t, err)
	require.Same(t, legacyItem, item)

	item, err = c.GetContext(context.Background(), "key", WithLoaderContext[string, string](nil))
	require.NoError(t, err)
	require.Nil(t, item)

	c = New(WithLoader(legacyLoader))
	item, err = c.GetContext(context.Background(), "key")
	require.NoError(t, err)
	require.Same(t, legacyItem, item)
	_, err = c.GetContext(context.Background(), "key", WithLoaderContext(contextLoader))
	require.ErrorIs(t, err, wantErr)
}
