package adminface

type EscrowPublisher interface {
	PublishEscrowSettled(id uint64, settler string, totalPayout, fees, remainder uint64) error
}

type EscrowRequest struct {
	ID     *uint64 `json:"id,omitempty"`
	Settle bool    `json:"settle,omitempty"`
}
