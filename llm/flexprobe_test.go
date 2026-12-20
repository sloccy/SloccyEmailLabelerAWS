package llm

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

// probeFake answers Converse with a per-model error and records which models were called.
type probeFake struct {
	converseAPI
	errs   map[string]error
	mu     sync.Mutex
	called map[string]bool
}

func (f *probeFake) Converse(_ context.Context, in *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	id := aws.ToString(in.ModelId)
	f.mu.Lock()
	f.called[id] = true
	f.mu.Unlock()
	if in.Messages == nil || len(in.Messages) != 0 || in.ServiceTier == nil || in.ServiceTier.Type != types.ServiceTierTypeFlex {
		return nil, errors.New("unexpected probe shape")
	}
	return &bedrockruntime.ConverseOutput{}, f.errs[id]
}

func TestMarkProbedFlex(t *testing.T) {
	invalid := func(msg string) error { return &types.ValidationException{Message: aws.String(msg)} }
	fake := &probeFake{
		called: map[string]bool{},
		errs: map[string]error{
			"unsupported": invalid("The provided service tier is not supported for this model."),
			"supported":   invalid("A conversation must start with a user message."),
			"timeout":     context.DeadlineExceeded,
			"denied":      &types.AccessDeniedException{},
		},
	}
	opts := []ModelOption{{ID: "unsupported"}, {ID: "supported"}, {ID: "timeout"}, {ID: "denied"}, {ID: "success"}, {ID: "listed", Flex: true}, {ID: "priced"}}
	unlisted := map[string]bool{"unsupported": true, "supported": true, "timeout": true, "denied": true, "success": true, "listed": true}
	(&Client{br: fake}).markProbedFlex(context.Background(), opts, unlisted)

	want := map[string]bool{"supported": true, "listed": true}
	for _, o := range opts {
		if o.Flex != want[o.ID] {
			t.Errorf("%s: Flex = %v, want %v", o.ID, o.Flex, want[o.ID])
		}
	}
	if fake.called["listed"] {
		t.Error("probed a model the Price List already marks flex")
	}
	if fake.called["priced"] {
		t.Error("probed a model the price catalogs already list")
	}
}

func TestFillFlexPrices(t *testing.T) {
	const u = CostUnknown
	opts := []ModelOption{
		{ID: "derived", Flex: true, InputCostPer1M: 4, OutputCostPer1M: 20, FlexCostPer1M: u, FlexOutputCostPer1M: u},
		{ID: "published", Flex: true, InputCostPer1M: 4, OutputCostPer1M: 20, FlexCostPer1M: 1, FlexOutputCostPer1M: 7},
		{ID: "unpriced", Flex: true, InputCostPer1M: u, OutputCostPer1M: u, FlexCostPer1M: u, FlexOutputCostPer1M: u},
		{ID: "not-flex", InputCostPer1M: 4, OutputCostPer1M: 20, FlexCostPer1M: u, FlexOutputCostPer1M: u},
	}
	fillFlexPrices(opts)

	want := map[string][2]float64{"derived": {2, 10}, "published": {1, 7}, "unpriced": {u, u}, "not-flex": {u, u}}
	for _, o := range opts {
		if got := [2]float64{o.FlexCostPer1M, o.FlexOutputCostPer1M}; got != want[o.ID] {
			t.Errorf("%s: flex prices = %v, want %v", o.ID, got, want[o.ID])
		}
	}
}
