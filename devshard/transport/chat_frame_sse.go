package transport

import (
	"devshard/gatewayprotocol/sseclass"
	"devshard/gatewayprotocol/sseframe"
)

type sseKind = sseclass.Kind

const (
	sseIgnore   = sseclass.Ignore
	sseContent  = sseclass.Content
	sseTerminal = sseclass.Terminal
	sseProtocol = sseclass.Protocol
	sseFinish   = sseclass.Finish
)

type sseClass struct {
	kind   sseKind
	finish bool
	done   bool
	failed bool
}

func toSSEClass(class sseclass.Class) sseClass {
	return sseClass{kind: class.Kind, finish: class.Finish, done: class.Done, failed: class.Failed}
}

type sseFold struct {
	class          sseClass
	sawFinish      bool
	active         bool
	carryNewline   bool
	carryCRLF      bool
	oversizeLine   bool
	oversizeLastCR bool
	stop           bool
}

func (f sseFold) lineFold() sseclass.LineFold {
	return sseclass.LineFold{
		Class:     sseclass.Class{Kind: f.class.kind, Finish: f.class.finish, Done: f.class.done, Failed: f.class.failed},
		SawFinish: f.sawFinish,
		Stop:      f.stop,
	}
}

func (f sseFold) withLineFold(lineFold sseclass.LineFold) sseFold {
	f.class = toSSEClass(lineFold.Class)
	f.sawFinish = lineFold.SawFinish
	f.stop = lineFold.Stop
	return f
}

func (f sseFold) resolved() sseClass {
	return toSSEClass(f.lineFold().Resolved())
}

func classifySSE(event []byte) sseKind {
	return sseclass.Classify(event).Kind
}

func scanSSE(event []byte) sseClass {
	return toSSEClass(sseclass.Classify(event))
}

func foldSSEBytes(fold sseFold, data []byte) sseFold {
	return fold.withLineFold(sseclass.FoldBytes(fold.lineFold(), data))
}

func sseEventContentToken(event []byte) bool {
	return sseclass.ContentToken(event)
}

func indexSSEEventEnd(p []byte) int {
	return sseframe.IndexEventEnd(p)
}

// ContentTokens counts finished SSE events that the signature schedule counts as content tokens.
func ContentTokens(p []byte) int {
	n := 0
	for len(p) > 0 {
		i := indexSSEEventEnd(p)
		if i < 0 {
			return n
		}
		if sseEventContentToken(p[:i]) {
			n++
		}
		p = p[i:]
	}
	return n
}

func sseEventTerminal(event []byte) bool {
	return classifySSE(event) == sseTerminal
}

func sseEventCarriesOutput(event []byte) bool {
	return sseEventContentToken(event) || sseEventTerminal(event)
}
