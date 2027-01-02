package host

import "devshard/types"

type CompositeChecker struct {
	checkers []AcceptanceChecker
}

func NewCompositeChecker(checkers ...AcceptanceChecker) *CompositeChecker {
	return &CompositeChecker{checkers: checkers}
}

func (c *CompositeChecker) Check(st types.EscrowState, applied []*types.DevshardTx) error {
	for _, ch := range c.checkers {
		if err := ch.Check(st, applied); err != nil {
			return err
		}
	}
	return nil
}
