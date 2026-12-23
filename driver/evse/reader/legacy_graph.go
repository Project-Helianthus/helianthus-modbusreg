package reader

import (
	"errors"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// LegacyGraph is the configured station, charger and connector of a heartbeat
// listener, with the two relations between them.
type LegacyGraph struct {
	EVSE, Connector semreg.ResourceID
	Resources       []semreg.Resource
	Relations       []semreg.RelationInstance
}

// NewLegacyGraph states the graph from the three labels in the way GraphConfig
// states a charger. The connector has no configured slot number, so its label
// is its slot. The identifiers follow the instance, the kinds and the labels.
func NewLegacyGraph(asset semreg.AssetID, station, evse, connector string, identity driver.ResourceIdentity) (LegacyGraph, error) {
	if station == "" || evse == "" || connector == "" {
		return LegacyGraph{}, errors.New("graph station, evse and connector labels are required")
	}
	if identity == nil {
		return LegacyGraph{}, errors.New("graph needs the session resource identity port")
	}
	plan := GraphConfig{Station: station, EVSE: evse, Connectors: []GraphConnector{{Label: connector, Slot: connector}}}.Plan()
	records, err := ChargerPublication{Asset: asset, Connector: connector}.graphRecords(plan, identity)
	if err != nil {
		return LegacyGraph{}, err
	}
	for _, resource := range records.resources {
		if err := resource.Validate(); err != nil {
			return LegacyGraph{}, err
		}
	}
	for _, relation := range records.relations {
		if err := relation.Validate(); err != nil {
			return LegacyGraph{}, err
		}
	}
	return LegacyGraph{EVSE: records.evse, Connector: records.connector, Resources: records.resources, Relations: records.relations}, nil
}
