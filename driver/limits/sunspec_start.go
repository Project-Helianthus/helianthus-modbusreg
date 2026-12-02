package limits

import (
	"context"
	"errors"

	"github.com/Project-Helianthus/helianthus-modbusreg/sunspec"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sunSpecStartOwner interface {
	start(context.Context, driver.Session, *sunspec.ChainSnapshot) error
}

// StartSunSpecFromChain initializes a setting owner from the terminal chain
// the same managed instance just acquired. Native commands still read the
// current chain through the owner's configured register access.
func StartSunSpecFromChain(ctx context.Context, session driver.Session, owner sunSpecStartOwner, snapshot sunspec.ChainSnapshot) error {
	if _, ok := snapshot.WireChain(); !ok {
		return errors.New("SunSpec startup requires a complete native chain")
	}
	return owner.start(ctx, session, &snapshot)
}

func startSunSpecChain(snapshot *sunspec.ChainSnapshot, unit byte, base uint16, read func() (sunspec.ChainSnapshot, error)) (sunspec.ChainSnapshot, error) {
	if snapshot == nil {
		return read()
	}
	views := snapshot.SourceViews()
	if len(views) == 0 || views[0].Record().LogicalOffset != base {
		return sunspec.ChainSnapshot{}, errors.New("SunSpec startup chain has a different register base")
	}
	for _, view := range views {
		if view.Record().UnitID != unit {
			return sunspec.ChainSnapshot{}, errors.New("SunSpec startup chain has a different unit")
		}
	}
	return *snapshot, nil
}
