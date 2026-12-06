package limits

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-modbusreg/internal/manifestresult"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
)

const (
	bessBaseHeader = endHeader
	bessBankHeader = bessBaseHeader + 64
	bessNextBank   = bessBankHeader + 92
	bessString     = bessNextBank + 60
)

func bessHandImage(base uint16) []uint16 {
	cells := make([]uint16, int(base)+bessString+64+2)
	copy(cells, handImage(base))
	cells[base+bessBaseHeader], cells[base+bessBaseHeader+1] = 802, 62
	cells[base+bessBaseHeader+56] = 0xffff
	cells[base+bessBankHeader], cells[base+bessBankHeader+1], cells[base+bessBankHeader+2] = 803, 90, 2
	cells[base+bessNextBank], cells[base+bessNextBank+1], cells[base+bessNextBank+2] = 803, 58, 1
	cells[base+bessString], cells[base+bessString+1], cells[base+bessString+2], cells[base+bessString+3] = 804, 62, 9, 1
	cells[base+bessString+64] = 0xffff
	return cells
}

func bessHandLink(t *testing.T) *scriptedLink {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	peer := &scriptedPeer{units: map[byte][]uint16{1: bessHandImage(40000), 2: bessHandImage(41000)}}
	go func() { _ = peer.serve(server) }()
	return &scriptedLink{conn: client, peer: peer}
}

func bessFrameCount(link *scriptedLink) int {
	link.peer.mu.Lock()
	defer link.peer.mu.Unlock()
	return len(link.peer.frames)
}

func bessHandCases() []handCase {
	var out []handCase
	for _, chain := range handChains() {
		for _, tc := range []struct {
			point string
			addr  uint16
			arg   string
			word  uint16
		}{
			{"m802.o6.SocRsvMax", bessBaseHeader + 9, `{"coefficient":875,"exponent":-1}`, 875},
			{"m802.o6.SoCRsvMin", bessBaseHeader + 10, `{"coefficient":12,"exponent":0}`, 120},
			{"m802.o6.CtrlHb", bessBaseHeader + 19, `{"word":0}`, 0},
			{"m802.o6.AlmRst", bessBaseHeader + 20, `{"word":1}`, 1},
			{"m802.o6.SetOp", bessBaseHeader + 50, `{"word":2}`, 2},
			{"m802.o6.SetInvState", bessBaseHeader + 51, `{"word":3}`, 3},
			{"m803.o7.string1.StrSetEna", bessBankHeader + 56, `{"word":1}`, 1},
			{"m803.o7.string1.StrSetCon", bessBankHeader + 57, `{"word":2}`, 2},
			{"m803.o7.string2.StrSetEna", bessBankHeader + 88, `{"word":2}`, 2},
			{"m803.o7.string2.StrSetCon", bessBankHeader + 89, `{"word":1}`, 1},
			{"m803.o8.string1.StrSetEna", bessNextBank + 56, `{"word":2}`, 2},
			{"m803.o8.string1.StrSetCon", bessNextBank + 57, `{"word":1}`, 1},
			{"m804.o9.SetCon", bessString + 37, `{"word":2}`, 2},
		} {
			out = append(out, handCase{chain.label + "." + tc.point, chain.unit, chain.base + tc.addr, tc.arg, tc.word})
		}
	}
	return out
}

func TestSunSpecBESSHandWritesExactFrames(t *testing.T) {
	top := t
	link := bessHandLink(t)
	rt, family := openHand(t, link)
	root := family.session.Native().Root()
	cut, found := handList(t, rt, root)
	cases := bessHandCases()
	if len(found) != len(handCases())+len(cases) || len(link.peer.writtenFrames()) != 0 {
		t.Fatalf("registered methods=%d, writes=%d", len(found), len(link.peer.writtenFrames()))
	}
	before := bessFrameCount(link)
	for _, local := range []string{
		"chain-a.m804.o9.SetEna", "chain-a.m804.o9.module1.SetCon",
		"chain-a.m803.o7.string3.StrSetCon", "chain-a.m803.o8.string2.StrSetCon",
		"chain-a.m802.o6.ReqInvState", "chain-a.m803.o7.module1.StrSetCon",
	} {
		_, err := rt.Prepare(context.Background(), cut.ID(), handOutsideRef(t, root, local), tree.Input{Encoded: []byte(`{"word":1}`)})
		if err == nil {
			t.Errorf("unsupported method %s was callable", local)
		}
		if local == "chain-a.m804.o9.SetEna" && err != nil {
			logBESSComparison(t, t, "804-setena-read-only", "refused", "", local, "1", bessFrameCount(link)-before,
				bessComparisonField{"native.outcome", "read-only", "read-only"},
				bessComparisonField{"native.command_value", nil, nil})
		}
	}
	if bessFrameCount(link) != before {
		t.Fatal("unsupported method sent a frame")
	}
	for _, item := range cases {
		t.Run(item.local, func(t *testing.T) {
			result, err, frames := handInvoke(t, rt, cut, link, found[item.local], item.arg)
			if err != "" || frames != 1 {
				t.Fatalf("error %q frames %d", err, frames)
			}
			writes := link.peer.writtenFrames()
			frame := writes[len(writes)-1]
			addr, qty, words := wordsOf(t, frame)
			if frame[6] != item.unit || frame[7] != 16 || addr != item.addr || qty != 1 || words[0] != item.word {
				t.Fatalf("unexpected frame %x for %+v", frame, item)
			}
			if result.WriteStatus != "acknowledged" || result.Readback != "match" || len(result.Reread) != 1 || result.Reread[0] != item.word {
				t.Fatalf("unexpected result %+v", result)
			}
			if strings.HasPrefix(item.local, "chain-a.") {
				logBESSComparison(t, top, bessCaseName(strings.TrimPrefix(item.local, "chain-a.")), "observed",
					fmt.Sprintf("%04x", words[0]), item.local, item.arg, frames,
					bessComparisonField{"native.command_word", item.word, words[0]},
					bessComparisonField{"native.outcome", "acknowledged", result.WriteStatus},
					bessComparisonField{"native.readback", "match", result.Readback},
					bessComparisonField{"native.readback_word", item.word, result.Reread[0]})
			}
			logBESSPriorComparison(t, top, item, result, frames, frame[6], frame[7], addr, qty, words)
		})
	}
}

func logBESSPriorComparison(t, top *testing.T, item handCase, result handResult, frames int, unit, function byte, address, count uint16, words []uint16) {
	t.Helper()
	name := "bess-prior-" + bessCaseName(item.local)
	caseID := "bb04-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	if os.Getenv("MANIFEST_ROW") != name || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected BESS prior comparison identity for %s", caseID)
	}
	key, err := json.Marshal(map[string]any{"argument": json.RawMessage(item.arg), "method": item.local, "unit": unit})
	if err != nil {
		t.Fatal(err)
	}
	resultFile := manifestresult.New(top, caseID, manifestresult.Retained)
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, name)
	t.Logf("MANIFEST_INPUT raw=%s", key)
	for _, field := range []bessComparisonField{
		{"native.acknowledgement", "acknowledged", result.WriteStatus},
		{"native.function_code", 16, function},
		{"native.readback", "match", result.Readback},
		{"native.readback_words", []uint16{item.word}, result.Reread},
		{"native.send_count", 1, frames},
		{"native.word_address", item.addr, address},
		{"native.word_count", 1, count},
		{"native.written_words", []uint16{item.word}, words},
	} {
		payload, err := json.Marshal(map[string]any{"field": field.name, "expected": field.want, "observed": field.observed})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}

func TestSunSpecBESSHandRefusalsSendNoWrite(t *testing.T) {
	link := bessHandLink(t)
	rt, family := openHand(t, link)
	cut, found := handList(t, rt, family.session.Native().Root())
	for _, tc := range []struct {
		point, arg, reason string
	}{
		{"m802.o6.SocRsvMax", `{"word":200}`, "raw-word-wrong-argument-kind"},
		{"m802.o6.SoCRsvMin", `{"coefficient":-1,"exponent":0}`, "negative-reserve"},
		{"m802.o6.CtrlHb", `{"word":65535}`, "unavailable-word"},
		{"m802.o6.AlmRst", `{"word":0}`, "completion-value-not-command"},
		{"m802.o6.SetOp", `{"word":3}`, "undeclared-value"},
		{"m802.o6.SetInvState", `{"word":4}`, "undeclared-value"},
		{"m803.o7.string1.StrSetEna", `{"word":0}`, "completion-value-not-command"},
		{"m803.o7.string2.StrSetCon", `{"word":3}`, "undeclared-value"},
		{"m804.o9.SetCon", `{"word":0}`, "completion-value-not-command"},
	} {
		before := bessFrameCount(link)
		_, err, frames := handInvoke(t, rt, cut, link, found["chain-a."+tc.point], tc.arg)
		if err == "" || frames != 0 || bessFrameCount(link) != before {
			t.Errorf("%s refused argument %s: error %q write frames %d total frames %d", tc.point, tc.arg, err, frames, bessFrameCount(link)-before)
		}
		name := bessCaseName(tc.point) + "-refused"
		if os.Getenv("MANIFEST_CASE") == "bb04-bess-"+name {
			observed := bessRefusalLabel(t, err, tc.arg)
			logBESSComparison(t, t, name, "refused", "", "chain-a."+tc.point, tc.arg, frames,
				bessComparisonField{"native.refusal", tc.reason, observed},
				bessComparisonField{"native.readback", nil, nil})
		}
	}
	for _, tc := range []struct {
		point, name string
		at          uint16
		value       uint16
		arg         string
	}{
		{"m802.o6.SoCRsvMin", "reserve-scale-unavailable", bessBaseHeader + 56, 0x8000, `{"coefficient":1,"exponent":0}`},
		{"m803.o7.string2.StrSetEna", "bank-point-unimplemented", bessBankHeader + 88, 0xffff, `{"word":1}`},
		{"m803.o8.string1.StrSetCon", "bank-repeat-unavailable", bessNextBank + 2, 0, `{"word":1}`},
		{"m804.o9.SetCon", "string-count-unavailable", bessString + 3, 0xffff, `{"word":1}`},
		{"m802.o6.CtrlHb", "base-header-mismatch", bessBaseHeader, 805, `{"word":2}`},
	} {
		link.peer.mu.Lock()
		cells := link.peer.units[1]
		old := cells[40000+tc.at]
		cells[40000+tc.at] = tc.value
		link.peer.mu.Unlock()
		_, err, frames := handInvoke(t, rt, cut, link, found["chain-a."+tc.point], tc.arg)
		link.peer.mu.Lock()
		cells[40000+tc.at] = old
		link.peer.mu.Unlock()
		if err == "" || frames != 0 {
			t.Errorf("%s after changing word %d: error %q frames %d", tc.point, tc.at, err, frames)
		}
		logBESSComparison(t, t, tc.name, "refused", "", "chain-a."+tc.point, tc.arg, frames,
			bessComparisonField{"native.readback", nil, nil})
	}
}

func TestSunSpecBESSHandRetainsZeroCompletionReadback(t *testing.T) {
	link := bessHandLink(t)
	flip := &handFlip{Registers: link, unit: 1, addr: 40000 + bessBaseHeader + 20}
	rt, family := openHand(t, flip)
	cut, found := handList(t, rt, family.session.Native().Root())
	for _, tc := range []struct {
		point string
		at    uint16
	}{
		{"m802.o6.AlmRst", bessBaseHeader + 20},
		{"m803.o7.string1.StrSetEna", bessBankHeader + 56},
		{"m803.o7.string2.StrSetCon", bessBankHeader + 89},
		{"m804.o9.SetCon", bessString + 37},
	} {
		flip.addr = 40000 + tc.at
		result, err, frames := handInvoke(t, rt, cut, link, found["chain-a."+tc.point], `{"word":1}`)
		if err != "" || frames != 1 || result.WriteStatus != "acknowledged" || result.Readback != "unknown" || len(result.Reread) != 1 || result.Reread[0] != 0 {
			t.Errorf("%s result %+v error %q frames %d", tc.point, result, err, frames)
			continue
		}
		if writes := link.peer.writtenFrames(); len(writes) != 0 {
			addr, count, words := wordsOf(t, writes[len(writes)-1])
			if addr != flip.addr || count != 1 {
				t.Fatalf("completion-zero selected %d/%d, want %d/1", addr, count, flip.addr)
			}
			logBESSComparison(t, t, bessCaseName(tc.point)+"-completion-zero", "observed", fmt.Sprintf("%04x", words[0]), "chain-a."+tc.point, `{"word":1}`, frames,
				bessComparisonField{"native.command_word", 1, words[0]},
				bessComparisonField{"native.outcome", "acknowledged", result.WriteStatus},
				bessComparisonField{"native.readback", "unknown", result.Readback},
				bessComparisonField{"native.readback_word", 0, result.Reread[0]})
		}
	}
}

type bessComparisonField struct {
	name           string
	want, observed any
}

func bessCaseName(method string) string {
	return strings.ReplaceAll(strings.ToLower(method), ".", "-")
}

func bessRefusalLabel(t *testing.T, reason, argument string) string {
	t.Helper()
	switch {
	case strings.Contains(reason, "wants a coefficient and an exponent"):
		return "raw-word-wrong-argument-kind"
	case strings.Contains(reason, "reserve value is unsigned"):
		return "negative-reserve"
	case strings.Contains(reason, "value cannot be encoded for SunSpec point"):
		switch argument {
		case `{"word":65535}`:
			return "unavailable-word"
		case `{"word":0}`:
			return "completion-value-not-command"
		default:
			return "undeclared-value"
		}
	default:
		t.Fatalf("unexpected native refusal: %q", reason)
		return ""
	}
}

func logBESSComparison(t, top *testing.T, name, state, raw, owner, argument string, count int, fields ...bessComparisonField) {
	t.Helper()
	caseID := "bb04-bess-" + name
	if os.Getenv("MANIFEST_CASE") != caseID {
		return
	}
	row := "bess-" + name
	if os.Getenv("MANIFEST_ROW") != row || os.Getenv("MANIFEST_ASSERTION") != "native" {
		t.Fatalf("unexpected BESS comparison identity for %s", caseID)
	}
	wantCount := 0
	if state == "observed" {
		wantCount = 1
	}
	resultFile := manifestresult.New(top, caseID, manifestresult.Specification)
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=native", caseID, row)
	t.Logf("MANIFEST_INPUT raw=%s qualifiers=qualified clock=clock.synthetic state=%s", raw, state)
	t.Logf("observed method=%s argument=%s", owner, argument)
	fields = append(fields, bessComparisonField{"native.send_count", wantCount, count})
	for _, field := range fields {
		payload, err := json.Marshal(map[string]any{"field": field.name, "expected": field.want, "observed": field.observed})
		if err != nil {
			t.Fatal(err)
		}
		resultFile.Logf(t, "MANIFEST_FIELD %s", payload)
	}
}

func TestSunSpecBESSHandUsesCurrentReserveScale(t *testing.T) {
	link := bessHandLink(t)
	rt, family := openHand(t, link)
	cut, found := handList(t, rt, family.session.Native().Root())
	link.peer.mu.Lock()
	link.peer.units[1][40000+bessBaseHeader+56] = 0xfffe
	link.peer.mu.Unlock()
	result, err, frames := handInvoke(t, rt, cut, link, found["chain-a.m802.o6.SocRsvMax"], `{"coefficient":375,"exponent":-2}`)
	if err != "" || frames != 1 || len(result.Written) != 1 || result.Written[0] != 375 {
		t.Fatalf("changed scale: result %+v error %q frames %d", result, err, frames)
	}
}

func TestSunSpecBESSHandPreservesLegacyMethods(t *testing.T) {
	link := bessHandLink(t)
	link.peer.mu.Lock()
	link.peer.units[1][40000+bessBankHeader+2] = 0xffff
	link.peer.mu.Unlock()
	rt, family := openHand(t, link)
	cut, found := handList(t, rt, family.session.Native().Root())
	for _, tc := range handCases() {
		if tc.local != "chain-a.m123.o2.Conn" && tc.local != "chain-a.m124.o4.InWRte" {
			continue
		}
		result, err, frames := handInvoke(t, rt, cut, link, found[tc.local], tc.arg)
		if err != "" || frames != 1 || result.WriteStatus != "" ||
			result.Readback != "match" || result.Address != tc.addr || len(result.Written) != 1 || result.Written[0] != tc.word {
			t.Fatalf("%s result %+v error %q frames %d", tc.local, result, err, frames)
		}
	}
	if _, ok := found["chain-a.m803.o7.string1.StrSetCon"]; ok {
		t.Fatal("bank with unavailable string count registered a command")
	}
	if _, ok := found["chain-a.m803.o8.string1.StrSetCon"]; !ok {
		t.Fatal("valid bank lost its command")
	}
}

func TestSunSpecBESSHandRetainsTransportOutcome(t *testing.T) {
	for _, tc := range []struct {
		mode, status string
	}{
		{"reject-second", "rejected"}, {"drop-second", "indeterminate"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			bank := &storageBank{units: map[uint8][]uint16{1: bessHandImage(40000), 2: bessHandImage(41000)}, mode: tc.mode, writes: 1}
			_, family := openHand(t, bank)
			ctx := context.Background()
			result, err := family.invoke(ctx, bessHeartbeat(t, family), []byte(`{"word":12}`))
			if err != nil {
				t.Fatal(err)
			}
			var got handResult
			if err := json.Unmarshal(result, &got); err != nil {
				t.Fatal(err)
			}
			if got.WriteStatus != tc.status || got.Readback != "unknown" || len(got.Reread) != 0 || len(bank.written()) != 1 {
				t.Fatalf("outcome %+v, writes %+v", got, bank.written())
			}
			if tc.status == "rejected" && (got.ExceptionCode == nil || *got.ExceptionCode != 2) ||
				tc.status == "indeterminate" && got.ExceptionCode != nil {
				t.Fatalf("unexpected exception code in %s", result)
			}
		})
	}
}

func TestSunSpecStartupChainRejectsAnotherUnitOrBase(t *testing.T) {
	ctx := context.Background()
	link := bessHandLink(t)
	_, family := openHand(t, link)
	snapshot, err := family.readChain(ctx, Inverter{Unit: 1, Base: 40000})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field string
		unit  byte
		base  uint16
	}{
		{field: "unit", unit: 2, base: 40000},
		{field: "register base", unit: 1, base: 41000},
	} {
		t.Run(tc.field, func(t *testing.T) {
			before := bessFrameCount(link)
			owner := NewSunSpecByHand(Config{Access: link, Inverters: []Inverter{{Unit: tc.unit, Base: tc.base, Label: "mismatch"}}})
			err := StartSunSpecFromChain(ctx, family.session, owner, snapshot)
			if err == nil || !strings.Contains(err.Error(), "different "+tc.field) || owner.running {
				t.Fatalf("startup with a different %s: running=%t, error=%v", tc.field, owner.running, err)
			}
			if bessFrameCount(link) != before {
				t.Fatal("a different chain identity triggered a fresh wire read")
			}
		})
	}
}

func bessHeartbeat(t *testing.T, family *SunSpecByHand) handPoint {
	t.Helper()
	points, err := family.collect(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, point := range points {
		if point.id.local() == "chain-a.m802.o6.CtrlHb" {
			return point
		}
	}
	t.Fatal("heartbeat method absent")
	return handPoint{}
}
