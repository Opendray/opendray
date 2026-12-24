package providers

import (
	"context"
	"testing"
)

func TestMuseModels_CachesSuccessAndFallsBack(t *testing.T) {
	calls := 0
	orig := museModelLister
	t.Cleanup(func() {
		museModelLister = orig
		museModelsCache, museModelsFailed = nil, nil
	})

	museModelsCache, museModelsFailed = nil, nil
	museModelLister = func(context.Context) []ModelOption {
		calls++
		return []ModelOption{{Value: "", Label: "Default", Recommended: true}}
	}
	got := museModels(context.Background())
	if len(got) != 2 || got[1].Value != "muse-spark-1.2" {
		t.Fatalf("without a listing, offer Default + muse-spark-1.2; got %v", got)
	}
	museModels(context.Background())
	if calls != 1 {
		t.Errorf("a failed listing must be retried at most once per minute; lister ran %d times", calls)
	}
	museModelsFailedAt = museModelsFailedAt.Add(-2 * museModelsRetry)
	museModels(context.Background())
	if calls != 2 {
		t.Errorf("a failed listing must be retried after the retry window; lister ran %d times", calls)
	}

	calls = 0
	museModelsFailed = nil // muse comes back online
	museModelLister = func(context.Context) []ModelOption {
		calls++
		return []ModelOption{{Value: "", Label: "Default"}, {Value: "muse-spark-1.3", Label: "muse-spark-1.3"}}
	}
	museModels(context.Background())
	got = museModels(context.Background())
	if calls != 1 || len(got) != 2 || got[1].Value != "muse-spark-1.3" {
		t.Errorf("a successful listing must be cached; calls=%d got=%v", calls, got)
	}
}
