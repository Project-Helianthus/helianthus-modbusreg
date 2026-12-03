package sunspec

import "testing"

func TestDERStorageCapacityPreservesStorageStatus(t *testing.T) {
	registry := listedRegistry(t, ModelsRevisionV2)
	plan, err := NewListedChainPlan([]uint16{1, 713}, []uint16{40000}, ChainLimits{MaxTotalWords: 90, MaxOccurrences: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		word   uint16
		symbol string
	}{
		{0, "OK"},
		{1, "WARNING"},
		{2, "ERROR"},
		{3, ""},
	} {
		capacity := v2DERModelWords(t, registry, 713, 7, map[string][]uint16{"Sta": {tc.word}})
		decisions := evaluateFixtureCapabilities(t, walkListedChain(t, plan, [][]uint16{derCommonFixtureWords(t), capacity}))
		if len(decisions) != 1 || !decisions[0].Admitted() {
			t.Fatalf("status %d: unexpected decisions %+v", tc.word, decisions)
		}
		facts := decisions[0].Facts()
		if _, ok := capabilityFactByID(facts, "storage.status.charge_state"); ok {
			t.Errorf("Model 713 status %d appeared as charging state", tc.word)
		}
		status, ok := capabilityFactByID(facts, "storage.status.operating_health")
		if !ok {
			t.Errorf("missing Model 713 operating status %d", tc.word)
			continue
		}
		number, symbol, ok := status.SourceValue().Enum()
		if !ok || number != uint64(tc.word) || symbol != tc.symbol {
			t.Errorf("source status = (%d, %q, %t), want (%d, %q, true)", number, symbol, ok, tc.word, tc.symbol)
		}
		number, symbol, ok = status.Value().Enum()
		if tc.symbol == "" {
			if ok {
				t.Errorf("unknown status %d projected as %q", number, symbol)
			}
		} else if !ok || number != uint64(tc.word) || symbol != tc.symbol {
			t.Errorf("projected status = (%d, %q, %t), want (%d, %q, true)", number, symbol, ok, tc.word, tc.symbol)
		}
	}
}
