package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/sloccy/ollamail-aws/llm"
)

type fakeModelCache struct {
	val    string
	at     time.Time
	getErr error
	puts   int
}

func (f *fakeModelCache) GetModelCache(context.Context) (string, time.Time, error) {
	return f.val, f.at, f.getErr
}

func (f *fakeModelCache) PutModelCache(_ context.Context, val string, at time.Time) error {
	f.val, f.at = val, at
	f.puts++
	return nil
}

func TestRefreshModels(t *testing.T) {
	list := func(id string) []llm.ModelOption {
		return []llm.ModelOption{{ID: id, InputCostPer1M: llm.CostUnknown, Flex: true}}
	}
	enc := func(id string) string {
		b, err := json.Marshal(list(id))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	fresh, stale, older := time.Now().Add(-time.Hour), time.Now().Add(-25*time.Hour), time.Now().Add(-48*time.Hour)
	broken := errors.New("boom")

	for _, tc := range []struct {
		name     string
		store    fakeModelCache
		mem      []llm.ModelOption
		memAt    time.Time
		fetchErr error
		want     string
		puts     int
	}{
		{name: "fresh memory", mem: list("mem"), memAt: fresh, want: "mem"},
		{name: "fresh stored", store: fakeModelCache{val: enc("stored"), at: fresh}, want: "stored"},
		{name: "stale everywhere", store: fakeModelCache{val: enc("stored"), at: stale}, want: "fetched", puts: 1},
		{name: "unreadable store", store: fakeModelCache{getErr: broken}, want: "fetched", puts: 1},
		{name: "corrupt store", store: fakeModelCache{val: "{", at: fresh}, want: "fetched", puts: 1},
		{name: "fetch fails, stored newer", store: fakeModelCache{val: enc("stored"), at: stale}, mem: list("mem"), memAt: older, fetchErr: broken, want: "stored"},
		{name: "fetch fails, memory only", mem: list("mem"), memAt: stale, fetchErr: broken, want: "mem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetch := func(context.Context) ([]llm.ModelOption, error) {
				if tc.fetchErr != nil {
					return nil, tc.fetchErr
				}
				return list("fetched"), nil
			}
			got, _ := refreshModels(context.Background(), &tc.store, fetch, tc.mem, tc.memAt)
			if !slices.Equal(got, list(tc.want)) {
				t.Errorf("models = %+v, want %q", got, tc.want)
			}
			if tc.store.puts != tc.puts {
				t.Errorf("cache writes = %d, want %d", tc.store.puts, tc.puts)
			}
		})
	}
}
