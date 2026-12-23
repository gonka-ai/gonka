package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strings"
)

var fs = token.NewFileSet()

func code(x ast.Node) string {
	var b bytes.Buffer
	if err := format.Node(&b, fs, x); err != nil {
		panic(err)
	}
	return b.String()
}

func check(ok bool) {
	if !ok {
		panic("unrecognized Go operation")
	}
}

func expr(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		switch code(x) {
		case "math.MaxUint64":
			return "umax"
		case "math.MaxInt64":
			return "max"
		case "types.WorkCoinsBpsScale":
			return "scale"
		}
	case *ast.BinaryExpr:
		op := map[string]string{">": ">", "-": "-", "||": "or", "!=": "distinct"}[x.Op.String()]
		check(op != "")
		return "(" + op + " " + expr(x.X) + " " + expr(x.Y) + ")"
	case *ast.CallExpr:
		check(code(x.Fun) == "uint64" && len(x.Args) == 1)
		return expr(x.Args[0])
	}
	panic(code(e))
}

func def(name, v string) { fmt.Printf("(define-fun %s () Int %s)\n", name, v) }

func guard(s ast.Stmt) string {
	g := s.(*ast.IfStmt)
	check(g.Init == nil && g.Else == nil && len(g.Body.List) == 1 && strings.HasPrefix(code(g.Body.List[0]), "return nil, 0, fmt.Errorf("))
	return expr(g.Cond)
}

func query(v string) { fmt.Printf("(push)\n(assert %s)\n(check-sat)\n(pop)\n", v) }

func verifyAdditions() {
	f, err := parser.ParseFile(fs, "inference-chain/x/inference/keeper/arithmetic.go", nil, 0)
	if err != nil {
		panic(err)
	}
	fmt.Println(`(push)
 (define-fun umax () Int (- word 1))
 (declare-const a Int)
 (declare-const b Int)
 (declare-const balance Int)
 (assert (and (<= 0 a umax) (<= 0 b umax) (<= (- 0 max 1) balance max)))`)
	condition := func(index int, signature, sum string) ast.Expr {
		fn := f.Decls[index].(*ast.FuncDecl)
		check(fn.Name.Name+strings.TrimPrefix(code(fn.Type), "func") == signature)
		body := fn.Body.List
		check(len(body) == 2 && code(body[1]) == "return "+sum+", false")
		g := body[0].(*ast.IfStmt)
		check(g.Init == nil && g.Else == nil && len(g.Body.List) == 1 && code(g.Body.List[0]) == "return 0, true")
		return g.Cond
	}
	unsigned := condition(1, "checkedAdd(a, b uint64) (uint64, bool)", "a + b")
	check(code(unsigned) == "a > math.MaxUint64-b")
	query("(xor " + expr(unsigned) + " (> (+ a b) umax))")

	signed := condition(2, "checkedAddInt64(balance int64, amount uint64) (int64, bool)", "balance + int64(amount)").(*ast.BinaryExpr)
	check(signed.Op == token.LOR && code(signed.Y) == "balance > math.MaxInt64-int64(amount)")
	query("(xor " + expr(signed.X) + " (> amount max))")
	fmt.Println("(assert (not " + expr(signed.X) + "))")
	query("(xor (> balance (- max amount)) (> (+ balance amount) max))")
	fmt.Println("(pop)")
}

func main() {
	f, err := parser.ParseFile(fs, "inference-chain/x/inference/keeper/work_coins.go", nil, 0)
	if err != nil {
		panic(err)
	}
	p, err := parser.ParseFile(fs, "inference-chain/x/inference/types/params.go", nil, 0)
	if err != nil {
		panic(err)
	}
	scale := ""
	ast.Inspect(p, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && v.Names[0].Name == "WorkCoinsBpsScale" {
			scale = strings.ReplaceAll(code(v.Values[0]), "_", "")
		}
		return true
	})
	check(scale == "10000")
	fun := f.Decls[1].(*ast.FuncDecl)
	check(fun.Name.Name == "CalculateWorkCoinsDistribution")
	check(code(fun.Type) == "func(gross map[string]uint64, rateBps uint32) (map[string]uint64, uint64, error)")
	b := fun.Body.List
	check(len(b) == 6 && code(b[1]) == "net := make(map[string]uint64, len(gross))" && code(b[2]) == "var totalGross, totalNet, totalBurn uint64" && code(b[5]) == "return net, totalBurn, nil")
	loop := b[3].(*ast.RangeStmt)
	check(code(loop.Key) == "addr" && code(loop.Value) == "amount" && code(loop.X) == "gross")
	fmt.Println(`(set-logic ALL)
 (define-fun word () Int 18446744073709551616)
 (define-fun max () Int 9223372036854775807)
 (declare-const rateBps Int)
 (declare-const amount Int)
 (declare-const totalGross Int)
 (declare-const totalBurn Int)
 (define-fun totalNet () Int (- totalGross totalBurn))
 (assert (<= 0 totalBurn totalGross max))
 (assert (<= 0 rateBps 4294967295))
 (assert (and (<= 0 amount) (< amount word)))`)
	verifyAdditions()
	def("scale", scale)
	query("(xor " + guard(b[0]) + " (> rateBps 10000))")
	fmt.Println("(assert (not " + guard(b[0]) + "))")
	body := loop.Body.List
	check(len(body) == 9)
	query("(xor " + guard(body[0]) + " (> (+ amount totalGross) max))")
	fmt.Println("(assert (not " + guard(body[0]) + "))")
	for _, s := range body[1:4] {
		a := s.(*ast.AssignStmt)
		check(a.Tok == token.DEFINE && len(a.Rhs) == 1)
		if c, ok := a.Rhs[0].(*ast.CallExpr); ok {
			args := []string{}
			for _, arg := range c.Args {
				args = append(args, expr(arg))
			}
			switch code(c.Fun) {
			case "bits.Mul64":
				check(len(args) == 2 && len(a.Lhs) == 2)
				def("product", "(* "+strings.Join(args, " ")+")")
				def(code(a.Lhs[0]), "(div product word)")
				def(code(a.Lhs[1]), "(mod product word)")
			case "bits.Div64":
				check(len(args) == 3 && args[2] == "scale" && len(a.Lhs) == 2 && code(a.Lhs[1]) == "_")
				query("(>= " + args[0] + " " + args[2] + ")")
				def(code(a.Lhs[0]), "(div (+ (* "+args[0]+" word) "+args[1]+") "+args[2]+")")
			default:
				panic(code(c))
			}
		} else {
			def(code(a.Lhs[0]), expr(a.Rhs[0]))
		}
	}
	check(code(body[5]) == "net[addr] = payout")
	for _, s := range body[6:] {
		a := s.(*ast.AssignStmt)
		check(a.Tok == token.ADD_ASSIGN && len(a.Lhs) == 1 && len(a.Rhs) == 1)
		lhs := code(a.Lhs[0])
		def("new"+lhs, "(+ "+lhs+" "+expr(a.Rhs[0])+")")
	}
	post := strings.NewReplacer("totalGross", "newtotalGross", "totalBurn", "newtotalBurn", "totalNet", "newtotalNet").Replace(guard(b[4]))
	query("(not (and (not " + guard(body[4]) + ") (not " + post + `) (<= 0 burn amount)
 (= burn (div (* amount rateBps) 10000))
 (= payout (- amount burn)) (<= 0 payout amount)
 (= newtotalGross (+ totalGross amount))
 (= newtotalBurn (+ totalBurn burn))
 (= newtotalNet (+ totalNet payout))
 (<= 0 newtotalBurn newtotalGross max)
 (<= 0 newtotalNet newtotalGross)
 (= newtotalGross (+ newtotalNet newtotalBurn))))`)
}
