// Package fronius owns the Fronius overlay of the SunSpec standard family:
// the Common identity and wire-chain evaluator, the documentary qualification card
// and the qualification observation it derives, the retained commit of
// qualified observations, and the offline provider cycle with its provider
// port.
//
// The package reads SunSpec chains, decoder registries and capability
// decisions only through the exported surface of the SunSpec standard-family
// package sunspec, depends otherwise only on the contracts of the module root
// package and imports no other vendor package.
package fronius
