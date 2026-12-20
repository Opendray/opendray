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
		museModelsCache = nil
	})

	museModelsCache = nil
	museModelLister = func(context.Context) []ModelOption {
		calls++
		return []ModelOption{{Value: "", Label: "Default", Recommended: true}}
	}
	got := museModels(context.Background())
	if len(got) != 2 || got[1].Value != "muse-spark-1.2" {
		t.Fatalf("without a listing, offer Default + muse-spark-1.2; got %v", got)
	}
	museModels(context.Background())
	if calls != 2 {
		t.Errorf("a failed listing must not be cached; lister ran %d times", calls)
	}

	calls = 0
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
