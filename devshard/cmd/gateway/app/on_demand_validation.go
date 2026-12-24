package app

import (
	"time"

	"devshard/cmd/gateway/config"
	"devshard/cmd/gateway/journal"
	"devshard/cmd/gateway/metrics"
	"devshard/cmd/gateway/ondemand"
	"devshard/cmd/gateway/registry"
	"devshard/cmd/gateway/store"
)

type onDemandValidations struct{ service *ondemand.Service }

type heldEscrows struct{ escrows *registry.Registry }

func (h heldEscrows) HoldSession(escrowID string) (ondemand.Session, func(), bool) {
	held, release, known := h.escrows.HoldSettlement(escrowID)
	if !known {
		return nil, nil, false
	}
	session, validates := held.(ondemand.Session)
	if !validates {
		release()
		return nil, nil, false
	}
	return session, release, true
}

func (o *onDemandValidations) open(configuration *config.Config, gatewayStore *store.Store, escrows *registry.Registry, telemetry *metrics.Metrics, events *journal.Journal, now func() time.Time) {
	o.service = ondemand.New(ondemand.Deps{
		Store:     gatewayStore,
		Escrows:   heldEscrows{escrows: escrows},
		Recorder:  metrics.NewOnDemandValidationRecorder(telemetry),
		Narrator:  events,
		Retention: time.Duration(configuration.Accounting.RetentionHours) * time.Hour,
		Now:       now,
	})
}

func (o *onDemandValidations) escrowRetiring(escrowID string, retiring registry.EscrowSession) {
	if session, validates := retiring.(ondemand.Session); validates {
		o.service.EscrowClosing(escrowID, session)
	}
}
