package fleetmetrics

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/openshift-online/gecko/controllers/util/logger"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Compile-only stub so the NodePool tests fail on their assertions. Replaced in
// the GREEN commit.
var nodePoolKind = kindSpec{
	kind:      "NodePool",
	totalName: "gecko_nodepools",
	totalHelp: "stub",
	condName:  "gecko_nodepools_conditions",
	condHelp:  "stub",
	list:      func(context.Context, client.Reader) ([]object, error) { return nil, nil },
}

// NewNodePoolCollector is a RED stub.
func NewNodePoolCollector(reg prometheus.Registerer, reader client.Reader, log logger.Logger) *Collector {
	return newCollector(reg, reader, log, nodePoolKind)
}
