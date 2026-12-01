package sunspec

import (
	"fmt"
	"testing"
)

func TestSunSpecBESSPointWords(t *testing.T) {
	r := listedRegistry(t, ModelsRevisionV2)
	base := make([]uint16, 64)
	base[0], base[1], base[56] = 802, 62, 0xffff
	snapshot := walkRegisteredGridChain(t, r, base)
	points := requirePointWrites(t, r, snapshot, 1)
	if len(points) != 6 {
		t.Fatalf("Model 802 offers %d writes, want 6", len(points))
	}
	tests := []struct {
		name   string
		offset uint16
		word   uint16
		value  any
		bad    any
	}{
		{"SocRsvMax", 9, 875, Decimal{Coefficient: 875, Exponent: -1}, Decimal{Coefficient: 8751, Exponent: -2}},
		{"SoCRsvMin", 10, 125, Decimal{Coefficient: 125, Exponent: -1}, Decimal{Coefficient: -1, Exponent: -1}},
		{"CtrlHb", 19, 0, uint16(0), uint16(0xffff)},
		{"AlmRst", 20, 1, uint16(1), uint16(0)},
		{"SetOp", 50, 1, uint16(1), uint16(0)},
		{"SetOp", 50, 2, uint16(2), uint16(3)},
		{"SetInvState", 51, 1, uint16(1), uint16(0)},
		{"SetInvState", 51, 2, uint16(2), uint16(4)},
		{"SetInvState", 51, 3, uint16(3), uint16(0xffff)},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.name, "/", tc.word), func(t *testing.T) {
			p := writePoint(t, points, "sunspec.der.v2.802."+tc.name, "", 0)
			requireWrite(t, p, tc.value, 40002+tc.offset, tc.word)
			requireNoWrite(t, p, tc.bad)
		})
	}
}

func TestSunSpecBESSPointAvailability(t *testing.T) {
	r := listedRegistry(t, ModelsRevisionV2)
	base := make([]uint16, 64)
	base[0], base[1], base[19], base[56] = 802, 62, 0xffff, 0x8000
	stringBlock := make([]uint16, 48)
	stringBlock[0], stringBlock[1], stringBlock[2] = 804, 46, 9
	unavailable := append([]uint16(nil), stringBlock...)
	unavailable[37] = 0xffff
	bank := make([]uint16, 92)
	bank[0], bank[1], bank[2], bank[88] = 803, 90, 2, 0xffff
	noStrings := make([]uint16, 28)
	noStrings[0], noStrings[1] = 803, 26
	snap := walkRegisteredGridChain(t, r, base, bank, stringBlock, unavailable, noStrings)
	for i, want := range []int{3, 3, 1, 0, 0} {
		if got := len(requirePointWrites(t, r, snap, uint32(i+1))); got != want {
			t.Errorf("occurrence %d offers %d writes, want %d", i+1, got, want)
		}
	}
	p := writePoint(t, requirePointWrites(t, r, snap, 2), "sunspec.der.v2.803.StrSetCon", "string", 2)
	requireWrite(t, p, uint16(1), 40066+89, 1)
	requireNoWrite(t, p, uint16(0))
	p = writePoint(t, requirePointWrites(t, r, snap, 3), "sunspec.der.v2.804.SetCon", "", 0)
	requireWrite(t, p, uint16(1), 40158+37, 1)
	requireWrite(t, p, uint16(2), 40158+37, 2)
	requireNoWrite(t, p, uint16(0))
}

func TestSunSpecBESSInvalidGeometryOffersNoWrite(t *testing.T) {
	r := listedRegistry(t, ModelsRevisionV2)
	for _, tc := range []struct{ id, length, offset, count uint16 }{
		{803, 58, 2, 0}, {803, 58, 2, 0xffff},
		{804, 62, 3, 2}, {804, 62, 3, 0xffff},
	} {
		t.Run(fmt.Sprint(tc.id, "/", tc.count), func(t *testing.T) {
			block := make([]uint16, int(tc.length)+2)
			block[0], block[1], block[tc.offset] = tc.id, tc.length, tc.count
			snap := walkRegisteredGridChain(t, r, block)
			if points, err := PointWrites(r, snap, 1); err == nil || len(points) != 0 {
				t.Fatalf("contradictory geometry returned %d points, err=%v", len(points), err)
			}
		})
	}
}
