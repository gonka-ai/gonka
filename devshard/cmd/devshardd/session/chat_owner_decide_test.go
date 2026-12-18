package session

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"devshard/transport/rpcserver"
)

func TestDecideOwner_EveryCombination(t *testing.T) {
	bools := []bool{false, true}
	for _, known := range bools {
		for _, creator := range []string{"", "gonka1creator"} {
			for _, peer := range []string{"gonka1creator", "gonka1other"} {
				for _, served := range bools {
					for _, settled := range bools {
						for _, epoch := range []uint64{4, 5} {
							for _, bindFails := range bools {
								f := ownerFacts{known: known, creator: creator, epoch: epoch, servedHere: served, settled: settled}
								name := fmt.Sprintf("%+v/%s/fails=%v", f, peer, bindFails)
								v := decideOwner(f, peer, 5, bindFails)
								identified := known && creator != "" && !settled
								require.Equal(t, identified && creator != peer, v == rpcserver.ChatOwnerNo, "%s: No exactly when the child knows another signer created it", name)
								eligible := served && epoch >= 5 && !bindFails
								require.Equal(t, identified && creator == peer && eligible, v == rpcserver.ChatOwnerYes, "%s: Yes only for the creator of an escrow this child can bind", name)
								if identified && creator != peer {
									for _, s2 := range bools {
										for _, e2 := range []uint64{4, 5} {
											for _, b2 := range bools {
												g := f
												g.servedHere, g.epoch = s2, e2
												require.Equal(t, rpcserver.ChatOwnerNo, decideOwner(g, peer, 5, b2), "%s: eligibility never turns a known non-owner into a stranger", name)
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
}
