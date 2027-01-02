package signing

// See docs/signature-verification.md, "3. The identity layer: `signing.SlotActors`".
type SlotActors struct {
	SlotKeys   map[uint32]string
	WarmKeys   map[uint32]string
	AcceptWarm func(slotID uint32, recovered, expected string) bool
}

func Exact(slotID uint32, key string) SlotActors {
	if key == "" {
		return SlotActors{}
	}
	return SlotActors{SlotKeys: map[uint32]string{slotID: key}}
}

func (a SlotActors) Expected(slotID uint32) (string, bool) {
	key, ok := a.SlotKeys[slotID]
	return key, ok && key != ""
}

func (a SlotActors) Allows(slotID uint32, recovered string) bool {
	if recovered == "" {
		return false
	}
	key, ok := a.Expected(slotID)
	if !ok {
		return false
	}
	if recovered == key {
		return true
	}
	if warm := a.WarmKeys[slotID]; warm != "" {
		return recovered == warm
	}
	for other, warm := range a.WarmKeys {
		if warm == "" || recovered != warm {
			continue
		}
		if a.SlotKeys[other] == key {
			return true
		}
	}
	return a.AcceptWarm != nil && a.AcceptWarm(slotID, recovered, key)
}
