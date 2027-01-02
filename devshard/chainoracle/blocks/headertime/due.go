package headertime

type DueSide struct {
	Due      bool
	Decision Decision
	Wall     bool
}

type DueEval struct {
	Active    DueSide
	Shadow    DueSide
	HasShadow bool
	Mismatch  bool
	Cause     string
}
