package huawei

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestSDongleStartupBudgetAgainstFirstCycle(t *testing.T) {
	fixture, cycle := h06FixtureCycle(t, "sdongle_provider_cycles.json", "start_identification")
	for _, count := range []int{1, 2, 246} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			units := startupReplayUnits(count, 100)
			rig := newH06Rig(t, fixture.Path, units)
			base := h06Script(t, rig.sources, fixture.Path, cycle)
			route := slices.IndexFunc(base, func(read h06Expected) bool { return read.unit == 1 })
			closing := route + 3
			if route < 0 || base[closing].unit != 100 || base[closing].offset != 37410 {
				t.Fatal("expected the closing search guard after the first route's capture")
			}
			firstChild := slices.IndexFunc(base[closing:], func(read h06Expected) bool { return read.unit == 1 }) + closing
			monitor := slices.Clone(base[firstChild:])
			// The harness normally supplies these reads automatically. Include
			// them explicitly so their busy replies and deadlines are exercised.
			monitor = slices.Insert(monitor, 3, ratingReadSteps(1)...)
			var script []h06Expected
			script = append(script, base[:route]...)
			for _, unit := range units {
				for _, read := range base[route:closing] {
					read.unit = unit
					if read.answer.page != nil && read.code == 3 {
						page := read.answer.page.clone()
						for index := range page.Objects {
							entry := &page.Objects[index].Value
							routed := bytes.ReplaceAll(*entry, []byte(";5=1;"), fmt.Appendf(nil, ";5=%d;", unit))
							page.ResponseBytes += len(routed) - len(*entry)
							*entry = routed
						}
						read.answer.page = &page
					}
					script = append(script, read)
				}
			}
			script = append(script, base[closing:firstChild]...)
			for _, unit := range units {
				for _, read := range monitor {
					read.unit = unit
					if unit == 1 && read.offset == 32064 {
						read.answer = h06Answer{err: h06Exception(read.function, 3)}
					}
					script = append(script, read)
				}
			}
			// One tolerated timeout precedes a full set of attempt slots. Busy
			// replies exercise the rest of the retry path with an answering peer.
			script = append(script[:1:1], startupWorstAttempts(script[1:])...)
			provider := rig.provider.(*SDongleReadOnlyProvider)
			budget, err := provider.StartupReadBudget(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			start := rig.clock.Now()
			out := rig.refresh(t, script...)
			actual := rig.clock.Now().Sub(start)
			if actual != budget {
				t.Fatalf("%d attempts took %v, requirement %v", out.WireAttempts, actual, budget)
			}
			if out.Outcome != ProviderCycleComplete || len(out.Children) != count || out.Children[0].Reason != ProviderReasonChildException ||
				out.Children[count-1].IdentifiedGeneration != out.Generation || out.Exchanges[0].Elapsed != ProviderFirstRequestTolerated {
				t.Fatalf("cycle %s/%s, %d children, first attempt %s", out.Outcome, out.Reason, len(out.Children), out.Exchanges[0].Elapsed)
			}
			if err := provider.Close(); err != nil || rig.session.Closes() != 1 {
				t.Fatalf("cleanup = %v, %d closes", err, rig.session.Closes())
			}
			t.Logf("%d routes, %d attempts, acquisition %v, requirement %v", count, out.WireAttempts, actual, budget)
		})
	}
}

func TestSmartLoggerStartupBudgetAgainstFirstCycle(t *testing.T) {
	const selection = "map0_series_wire_alias_selects_the_ma_v200_card"
	model := m85Case(t, selection).Input.ModelText
	profile := catalogProfileByCard(t, "MA-V200")
	for _, count := range []int{1, 2, 247} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			units := startupReplayUnits(count, 0)
			rig := newH06Rig(t, "SmartLogger", units)
			const counter = 65521
			guard := h06FC03(0, counter, 1, h06Answer{words: []uint16{7}})
			opening := startupWorstAttempts([]h06Expected{guard})
			opening[0], opening[1] = opening[1], opening[0]
			bracket := append(startupLoggerPages(units, model), guard)
			// Let the inventory and the closing counter take the entire
			// bracket allowance, including the cadence before each request.
			wireTime := 15*time.Second - time.Duration(len(bracket))*750*time.Millisecond
			for index := range bracket {
				bracket[index].answer.elapsed = wireTime / time.Duration(len(bracket))
			}
			bracket[len(bracket)-1].answer.elapsed += wireTime % time.Duration(len(bracket))
			script := append(opening, bracket...)
			reads := []h06Expected{h06FC2B(0, 1, 0, h06Answer{err: h06Exception(0x2b, 1)})}
			reads = withSyntheticPlantReads(rig.path, reads)
			admission := h06AdmissionWords(t, rig.sources, rig.path, 3, selection)
			for _, unit := range units {
				modelRead := h06Step{Function: "FC03", Unit: unit, Offset: 30000, Quantity: 15, Reply: h06Reply{Kind: "source", Case: selection}}
				reads = append(reads, h06FC03(unit, modelRead.Offset, modelRead.Quantity, h06CaseAnswer(t, modelRead)))
				for _, read := range admission {
					read.unit = unit
					reads = append(reads, read)
				}
				for _, step := range profile.Plan(unit) {
					answer := h06Answer{words: make([]uint16, step.Quantity)}
					if unit == 1 && step.Offset == 37000 {
						answer = h06Answer{err: h06Exception(3, 3)}
					}
					reads = append(reads, h06FC03(unit, step.Offset, step.Quantity, answer))
				}
			}
			script = append(script, startupWorstAttempts(reads)...)
			provider := rig.provider.(*SmartLoggerReadOnlyProvider)
			budget, err := provider.StartupReadBudget(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			start := rig.clock.Now()
			out := rig.refresh(t, script...)
			actual := rig.clock.Now().Sub(start)
			if actual != budget {
				t.Fatalf("%d attempts took %v, requirement %v", out.WireAttempts, actual, budget)
			}
			if out.Outcome != ProviderCycleComplete || len(out.Children) != count || out.Children[count-1].IdentifiedGeneration != out.Generation {
				t.Fatalf("cycle %s/%s, %d children", out.Outcome, out.Reason, len(out.Children))
			}
			if out.Exchanges[0].Elapsed != ProviderAtDeadline || !slices.ContainsFunc(out.Children[0].Groups, func(group ProviderGroupEvidence) bool {
				return group.Offset == 37000 && group.Outcome == SUN2000GroupException
			}) {
				t.Fatal("the opening counter did not retry or the missing battery group lost its evidence")
			}
			if err := provider.Close(); err != nil || rig.session.Closes() != 1 {
				t.Fatalf("cleanup = %v, %d closes", err, rig.session.Closes())
			}
			t.Logf("%d routes, %d attempts, acquisition %v, requirement %v", count, out.WireAttempts, actual, budget)
		})
	}
}

func startupReplayUnits(count int, excluded uint8) []uint8 {
	units := make([]uint8, 0, count)
	for unit := uint8(1); len(units) < count; unit++ {
		if unit != excluded {
			units = append(units, unit)
		}
	}
	return units
}

func startupLoggerPages(units []uint8, model string) []h06Expected {
	card := NewSmartLoggerObservedQualificationCard()
	objects := []GatewayInventoryObject{
		{ObjectID: 0x87, Value: []byte{byte(len(units) + 1)}},
		{ObjectID: 0x88, Value: fmt.Appendf(nil, "1=%s;2=%s;5=0", card.Model(), card.Firmware())},
	}
	for index, unit := range units {
		objects = append(objects, GatewayInventoryObject{ObjectID: uint8(0x89 + index), Value: fmt.Appendf(nil, "1=%s;5=%d;8=SUN2000", model, unit)})
	}
	var pages []h06Expected
	appendPage := func(objects []GatewayInventoryObject) {
		page := IdentificationPage{ReadDeviceIDCode: 3, Objects: objects, ResponseBytes: 7, DeclaredObjects: len(objects)}
		for _, object := range objects {
			page.ResponseBytes += 2 + len(object.Value)
		}
		if len(pages) > 0 {
			previous := pages[len(pages)-1].answer.page
			previous.More, previous.NextObjectID = true, objects[0].ObjectID
		}
		pages = append(pages, h06FC2B(0, 3, objects[0].ObjectID, h06Answer{page: &page}))
	}
	appendPage(objects[:2])
	for start := 2; start < len(objects); start += 25 {
		appendPage(objects[start:min(start+25, len(objects))])
	}
	return pages
}

func startupWorstAttempts(reads []h06Expected) []h06Expected {
	script := make([]h06Expected, 0, 4*len(reads))
	for _, read := range reads {
		timeout, busy := read, read
		timeout.answer = h06Answer{err: h06Timeout(), elapsed: 5 * time.Second}
		busy.answer = h06Answer{err: h06Exception(read.function, 6), elapsed: 5 * time.Second}
		read.answer.elapsed = 5 * time.Second
		script = append(script, busy, timeout, busy, read)
	}
	return script
}

func TestStartupBudgetDoesNotChangeCancellationOrClose(t *testing.T) {
	for _, family := range []string{"SmartLogger", "S-Dongle"} {
		for _, closeErr := range []error{nil, errors.New("synthetic close failure")} {
			t.Run(fmt.Sprintf("%s/close=%v", family, closeErr), func(t *testing.T) {
				rig := newH06Rig(t, family, []uint8{1})
				if err := rig.provider.Stop(); err != nil {
					t.Fatal(err)
				}
				session := startupCloseSession{h06Session: newH06Session("startup", rig.clock, rig.recorder), closeErr: closeErr}
				if err := rig.provider.Start(session); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				if _, err := rig.provider.Refresh(ctx); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled refresh = %v", err)
				}
				if calls := rig.recorder.Calls(); len(calls) != 0 {
					t.Fatalf("cancelled refresh sent %d requests", len(calls))
				}
				before := rig.clock.Now()
				if err := rig.provider.Close(); !errors.Is(err, closeErr) || session.Closes() != 1 || rig.clock.Now().Sub(before) != time.Second {
					t.Fatalf("close = %v, %d calls, took %v", err, session.Closes(), rig.clock.Now().Sub(before))
				}
			})
		}
	}
}

type startupCloseSession struct {
	*h06Session
	closeErr error
}

func (s startupCloseSession) Close() error {
	s.clock.Advance(time.Second)
	return errors.Join(s.h06Session.Close(), s.closeErr)
}
