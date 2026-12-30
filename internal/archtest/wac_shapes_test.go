package archtest

// 形状提取器：对自有面每条路由，定位其 handler 函数，静态读出请求绑定、
// 响应写出、错误码与 query 参数的形状，供 WAC 合规断言与错误码快照使用。
//
// 提取器不猜：认不出的请求体、响应、错误码与 query 参数名都用 $request /
// $response / $code / $query 占位，它们本身就是合规断言的违规项。同一函数内
// 经变量传递的形状沿赋值链求值；同包 helper 函数跟随有界调用树；把 gin 上下文
// 交给跟不进去的函数（深度用尽、跨包、方法调用）按 $response 占位登记，
// 不因认不出而静默跳过。
import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// repoRootRelative 是 archtest 包到仓根的相对路径。
const repoRootRelative = "../.."

// archTestPackages 是形状提取会读的包（handler 所在包及其 DTO 来源）。
var archTestPackages = []string{
	"controller", "model", "service", "common", "middleware", "relay", "types", "setting", "router", "dto", "i18n",
}

type srcPackage struct {
	name     string
	dir      string
	fset     *token.FileSet
	files    []*ast.File
	funcs    map[string]*ast.FuncDecl            // 包级函数名 → 声明
	methods  map[string]map[string]*ast.FuncDecl // 接收者类型名 → 方法名 → 声明
	structs  map[string]*ast.StructType          // 具名结构体类型
	consts   map[string]string                   // 字符串常量名 → 值
	varDecls map[string]ast.Expr                 // 包级 var 名 → 初始化表达式
	varTypes map[string]ast.Expr                 // 包级 var 名 → 声明类型
}

type repoTree struct {
	pkgs map[string]*srcPackage
}

func loadRepoTree(t *testing.T) *repoTree {
	t.Helper()
	tree := &repoTree{pkgs: map[string]*srcPackage{}}
	for _, rel := range archTestPackages {
		dir := filepath.Join(repoRootRelative, rel)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // 包不存在就跳过
		}
		pkg := &srcPackage{
			name: filepath.Base(rel), dir: dir, fset: token.NewFileSet(),
			funcs: map[string]*ast.FuncDecl{}, methods: map[string]map[string]*ast.FuncDecl{},
			structs: map[string]*ast.StructType{}, consts: map[string]string{},
			varDecls: map[string]ast.Expr{}, varTypes: map[string]ast.Expr{},
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			file, err := parser.ParseFile(pkg.fset, filepath.Join(dir, entry.Name()), nil, 0)
			if err != nil {
				t.Fatalf("archtest 解析 %s 失败: %v", filepath.Join(dir, entry.Name()), err)
			}
			pkg.files = append(pkg.files, file)
		}
		tree.indexPackage(pkg)
		tree.pkgs[pkg.name] = pkg
	}
	require.Contains(t, tree.pkgs, "controller", "archtest 必须读到 controller 包")
	return tree
}

func (tree *repoTree) indexPackage(pkg *srcPackage) {
	for _, file := range pkg.files {
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					pkg.funcs[d.Name.Name] = d
					continue
				}
				recv := receiverTypeName(d)
				if recv == "" {
					continue
				}
				if pkg.methods[recv] == nil {
					pkg.methods[recv] = map[string]*ast.FuncDecl{}
				}
				pkg.methods[recv][d.Name.Name] = d
			case *ast.GenDecl:
				isConst := d.Tok == token.CONST
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if st, ok := s.Type.(*ast.StructType); ok {
							pkg.structs[s.Name.Name] = st
						}
					case *ast.ValueSpec:
						for i, name := range s.Names {
							if s.Values != nil && i < len(s.Values) {
								if isConst {
									if str, ok := unquoteStringLit(s.Values[i]); ok {
										pkg.consts[name.Name] = str
									}
								} else {
									pkg.varDecls[name.Name] = s.Values[i]
								}
							}
							if s.Type != nil {
								pkg.varTypes[name.Name] = s.Type
							}
						}
					}
				}
			}
		}
	}
}

// findFunc 在全部已加载包里找包级函数名唯一匹配的声明。
func (tree *repoTree) findFunc(name string) (*ast.FuncDecl, *srcPackage) {
	var found *ast.FuncDecl
	var foundPkg *srcPackage
	for _, pkg := range tree.pkgs {
		if fd, ok := pkg.funcs[name]; ok {
			if found != nil {
				return nil, nil // 多义：拒绝猜测
			}
			found, foundPkg = fd, pkg
		}
	}
	return found, foundPkg
}

// findMethod 按接收者类型与方法名找声明；类型名跨包唯一时才返回。
func (tree *repoTree) findMethod(typeName, methodName string) (*ast.FuncDecl, *srcPackage) {
	var found *ast.FuncDecl
	var foundPkg *srcPackage
	for _, pkg := range tree.pkgs {
		if m, ok := pkg.methods[typeName][methodName]; ok {
			if found != nil {
				return nil, nil
			}
			found, foundPkg = m, pkg
		}
	}
	return found, foundPkg
}

// isGinContextType 报告类型表达式是不是 *gin.Context / gin.Context。
func isGinContextType(expr ast.Expr) bool {
	t := expr
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	sel, ok := t.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Context" && isPkgIdent(sel.X, "gin")
}

// isPkgIdent 报告表达式是不是对指定包名的标识符引用。
func isPkgIdent(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == name
}

// receiverIdentName 返回方法接收者的形参名（如 func (a ASRGateway) Receipt 的 a）。
func receiverIdentName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 || len(fd.Recv.List[0].Names) == 0 {
		return ""
	}
	return fd.Recv.List[0].Names[0].Name
}

func receiverTypeName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if ident, ok := t.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

// handlerFunc 是一个可提取形状的函数单位：函数声明或工厂函数返回的闭包字面量。
type handlerFunc struct {
	decl *ast.FuncDecl
	lit  *ast.FuncLit
	pkg  *srcPackage
}

// resolveHandlerName 从 gin RouteInfo.Handler 的运行时名定位函数单位。
// 方法值（-fm 后缀）定位方法声明；闭包（.funcN 后缀）回退到工厂函数
// （返回 gin.HandlerFunc 的函数）并取其 return 的 funcLit；运行时名带外层调用链
// （router.SetApiRouter.UpdateManagedCredentials.func9）时按末段函数名唯一匹配。
func (tree *repoTree) resolveHandlerName(raw string) ([]*handlerFunc, bool) {
	name := strings.TrimPrefix(raw, "github.com/QuantumNous/new-api/")
	name = strings.TrimSuffix(name, "-fm")
	if idx := strings.LastIndex(name, ".func"); idx >= 0 && isDigits(name[idx+len(".func"):]) {
		name = name[:idx]
	}
	segments := strings.Split(name, ".")
	if len(segments) >= 3 {
		if fd, pkg := tree.findMethod(segments[len(segments)-2], segments[len(segments)-1]); fd != nil {
			return []*handlerFunc{{decl: fd, pkg: pkg}}, true
		}
	}
	if len(segments) >= 2 {
		var fd *ast.FuncDecl
		var pkg *srcPackage
		// 运行时名带包名（controller.GetX）时按包内声明优先解析，避开跨包同名歧义。
		if pkgName := segments[len(segments)-2]; tree.pkgs[pkgName] != nil {
			fd, pkg = tree.pkgs[pkgName].funcs[segments[len(segments)-1]], tree.pkgs[pkgName]
		}
		if fd == nil {
			fd, pkg = tree.findFunc(segments[len(segments)-1])
		}
		if fd == nil {
			return nil, false
		}
		if lits := factoryFuncLits(fd); len(lits) > 0 {
			refs := make([]*handlerFunc, 0, len(lits))
			for _, lit := range lits {
				refs = append(refs, &handlerFunc{lit: lit, pkg: pkg})
			}
			return refs, true
		}
		return []*handlerFunc{{decl: fd, pkg: pkg}}, true
	}
	return nil, false
}

// factoryFuncLits 找出工厂函数直接 return 的 funcLit（如 UpdateManagedCredentials）。
func factoryFuncLits(fd *ast.FuncDecl) []*ast.FuncLit {
	if fd.Body == nil {
		return nil
	}
	var lits []*ast.FuncLit
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		for _, result := range ret.Results {
			if lit, ok := result.(*ast.FuncLit); ok {
				lits = append(lits, lit)
			}
		}
		return true
	})
	return lits
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// --- 形状求值 ---

type shapeKind int

const (
	shapeScalar shapeKind = iota
	shapeObject
	shapeOpaque
	shapeUnresolved
)

type shapeVal struct {
	kind       shapeKind
	keys       []string // 顶层 JSON 键（按出现顺序）
	fields     []string // 含嵌套对象的全部字段名（嵌套段写成 key.sub）
	unresolved string
	opaque     bool
	via        string
	codeValues []string // 错误体里 code 键的静态值集合；空表示无法静态求值
	hasCodeKey bool
	typeName   string // 具名类型（结构体/数组元素），用于形状标识
}

// typeRef 是静态求出的类型引用：具名结构体可展开字段。
type typeRef struct {
	kind      shapeKind
	structure *ast.StructType
	array     bool
	typeName  string
}

type localEnv struct {
	exprs map[string]ast.Expr // 变量名 → 赋值表达式（惰性求形状）
	types map[string]typeRef  // 变量名 → 声明类型
	// stringAssigns 收集变量收到的全部字符串字面量（switch 逐分支赋 code 的
	// 写法要收集全集，错误码快照才不漏）。
	stringAssigns map[string][]string
}

func newLocalEnv() *localEnv {
	return &localEnv{exprs: map[string]ast.Expr{}, types: map[string]typeRef{}, stringAssigns: map[string][]string{}}
}

// inheritStringAssigns 把外层环境的字符串赋值并进子环境。
func (e *localEnv) inheritStringAssigns(other *localEnv) {
	for k, v := range other.stringAssigns {
		e.stringAssigns[k] = append(append([]string{}, e.stringAssigns[k]...), v...)
	}
}

func (e *localEnv) child() *localEnv {
	c := newLocalEnv()
	for k, v := range e.exprs {
		c.exprs[k] = v
	}
	for k, v := range e.types {
		c.types[k] = v
	}
	e.inheritStringAssignsInto(c)
	return c
}

func (e *localEnv) inheritStringAssignsInto(c *localEnv) {
	for k, v := range e.stringAssigns {
		c.stringAssigns[k] = append(c.stringAssigns[k], v...)
	}
}

// shapeExtractor 持有单条路由的提取状态。
type shapeExtractor struct {
	tree     *repoTree
	pkg      *srcPackage
	budget   int
	visiting map[string]bool
	walked   map[*ast.FuncDecl]bool
	// boundLits 是绑定到局部变量的闭包字面量；walkedLits 记录已按调用点绑定
	// 走过的闭包。路由收尾时，从未被调用的绑定闭包按无形参绑定补走一遍。
	boundLits  []*ast.FuncLit
	walkedLits map[*ast.FuncLit]bool
}

const (
	maxCalleeDepth = 5
	maxNestDepth   = 4
	maxBudget      = 1500
)

var jsonTagRe = regexp.MustCompile(`json:"([^"]*)"`)

func unquoteStringLit(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, ok1 := unquoteStringLit(e.X)
		right, ok2 := unquoteStringLit(e.Y)
		return left + right, ok1 && ok2
	case *ast.ParenExpr:
		return unquoteStringLit(e.X)
	}
	return "", false
}

// wireFieldName 返回结构体字段序列化后的 JSON 名：json tag 优先，无 tag 用 Go
// 字段名；`json:"-"` 跳过；匿名嵌入结构体（无 tag）的字段提升到顶层。
func wireFieldName(field *ast.Field) (name string, embedded bool, skip bool) {
	if field.Tag != nil {
		tag, _ := strconv.Unquote(field.Tag.Value)
		if m := jsonTagRe.FindStringSubmatch(tag); m != nil {
			name = strings.SplitN(m[1], ",", 2)[0]
			if name == "-" {
				return "", false, true
			}
			return name, false, false
		}
	}
	if len(field.Names) == 0 {
		return "", true, false
	}
	return field.Names[0].Name, false, false
}

func (x *shapeExtractor) currentPkg() *srcPackage {
	if x.pkg != nil {
		return x.pkg
	}
	return x.tree.pkgs["controller"]
}

// typeRefOf 静态求类型表达式：具名结构体、匿名结构体、切片元素、指针、map。
func (x *shapeExtractor) typeRefOf(expr ast.Expr) typeRef {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return x.typeRefOf(t.X)
	case *ast.ParenExpr:
		return x.typeRefOf(t.X)
	case *ast.Ident:
		if isBasicTypeIdent(t.Name) {
			return typeRef{kind: shapeScalar, typeName: t.Name}
		}
		if st, ok := x.currentPkg().structs[t.Name]; ok {
			return typeRef{kind: shapeObject, structure: st, typeName: t.Name}
		}
		return x.findStructAnywhere(t.Name)
	case *ast.SelectorExpr:
		pkgName := ""
		typeName := t.Sel.Name
		if ident, ok := t.X.(*ast.Ident); ok {
			pkgName = ident.Name
		}
		if pkg, ok := x.tree.pkgs[pkgName]; ok {
			if st, ok := pkg.structs[typeName]; ok {
				return typeRef{kind: shapeObject, structure: st, typeName: typeName}
			}
			return typeRef{kind: shapeOpaque, typeName: pkgName + "." + typeName}
		}
		return typeRef{kind: shapeOpaque, typeName: pkgName + "." + typeName}
	case *ast.ArrayType:
		inner := x.typeRefOf(t.Elt)
		inner.array = true
		return inner
	case *ast.MapType:
		return typeRef{kind: shapeOpaque, typeName: "map"}
	case *ast.StructType:
		return typeRef{kind: shapeObject, structure: t, typeName: "inline"}
	case *ast.InterfaceType, *ast.Ellipsis, *ast.FuncType, *ast.ChanType, *ast.IndexExpr, *ast.IndexListExpr:
		return typeRef{kind: shapeOpaque}
	}
	return typeRef{kind: shapeOpaque}
}

// findStructAnywhere 按类型名在全部已加载包里找唯一匹配的结构体。
func (x *shapeExtractor) findStructAnywhere(name string) typeRef {
	var found typeRef
	for _, pkg := range x.tree.pkgs {
		if st, ok := pkg.structs[name]; ok {
			if found.structure != nil && found.structure != st {
				return typeRef{kind: shapeOpaque, typeName: name}
			}
			found = typeRef{kind: shapeObject, structure: st, typeName: name}
		}
	}
	if found.structure != nil {
		return found
	}
	return typeRef{kind: shapeOpaque, typeName: name}
}

func isBasicTypeIdent(name string) bool {
	switch name {
	case "string", "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16",
		"uint32", "uint64", "float32", "float64", "bool", "error", "byte", "rune", "uintptr", "any":
		return true
	}
	return false
}

// structShape 把结构体类型展开成形状（含匿名嵌入提升）。
func (x *shapeExtractor) structShape(st *ast.StructType, depth int) shapeVal {
	v := shapeVal{kind: shapeObject}
	for _, field := range st.Fields.List {
		name, embedded, skip := wireFieldName(field)
		if skip {
			continue
		}
		if embedded {
			if child := x.typeRefOf(field.Type); child.structure != nil && depth < maxNestDepth {
				nested := x.structShape(child.structure, depth+1)
				v.keys = append(v.keys, nested.keys...)
				v.fields = append(v.fields, nested.fields...)
			}
			continue
		}
		v.keys = append(v.keys, name)
		v.fields = append(v.fields, name)
		if depth >= maxNestDepth {
			continue
		}
		switch child := x.typeRefOf(field.Type); {
		case child.structure != nil:
			// 结构体字段一律展开，含切片元素（[]Struct）：JSON 数组本身没有键，
			// 元素字段按「字段.元素字段」记，不额外加键层（与顶层 shapeFromTypeRef
			// 同口径）。不能因为带 array 就跳过——否则元素字段静默消失。
			nested := x.structShape(child.structure, depth+1)
			v.fields = append(v.fields, prefixFields(name, nested.fields)...)
			if nested.opaque {
				v.opaque = true
			}
		case child.kind == shapeOpaque:
			// 不可静态展开的类型（map / any / 未知命名类型，含它们的切片）：
			// fail-closed 置 opaque 产生 $nested 占位，不静默跳过。
			v.opaque = true
		}
	}
	return v
}

func prefixFields(prefix string, fields []string) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, prefix+"."+f)
	}
	return out
}

// shapeFromTypeRef 从类型引用展开形状。数组取元素形状（顶层是 JSON 数组，
// 没有顶层键，字段按元素字段记）。
func (x *shapeExtractor) shapeFromTypeRef(tr typeRef) shapeVal {
	if tr.structure != nil {
		v := x.structShape(tr.structure, 0)
		v.typeName = tr.typeName
		if tr.array {
			v.keys = nil
			v.typeName = "[]" + tr.typeName
		}
		return v
	}
	switch tr.kind {
	case shapeScalar:
		return shapeVal{kind: shapeScalar, typeName: tr.typeName}
	case shapeOpaque:
		return shapeVal{kind: shapeOpaque, typeName: tr.typeName, via: "类型 " + tr.typeName + " 无法静态展开"}
	}
	return shapeVal{kind: shapeOpaque}
}

// --- 路由入口 ---

// extractRouteShapes 对一条自有面路由提取形状。同一路径在不同条件分支下可能
// 挂不同 handler（如 /api/sso/login 的 410 与旧链），全部并入同一条路由的形状。
// handler 定位不到时记 $request/$response 占位（归属不明默认检查）。
func (tree *repoTree) extractRouteShapes(handlers ...faceRoute) wacRoute {
	out := wacRoute{Method: handlers[0].Method, Path: handlers[0].Path}
	for _, route := range handlers {
		out.originHandlers = append(out.originHandlers, route.Handler)
	}
	x := &shapeExtractor{tree: tree, budget: maxBudget * len(handlers), visiting: map[string]bool{}, walked: map[*ast.FuncDecl]bool{}, walkedLits: map[*ast.FuncLit]bool{}}
	resolved := false
	for _, route := range handlers {
		refs, ok := tree.resolveHandlerName(route.Handler)
		if !ok {
			out.Requests = append(out.Requests, wacShape{ID: kindRequest + ":handler", Unresolved: unresolvedRequest, Via: route.Handler})
			out.Responses = append(out.Responses, wacShape{ID: kindResponse + ":handler", Unresolved: unresolvedResponse, Via: route.Handler})
			continue
		}
		resolved = true
		for _, ref := range refs {
			x.pkg = ref.pkg
			if ref.lit != nil {
				x.walkScope(ref.lit.Type, ref.lit.Body, newLocalEnv(), &out, 0)
				continue
			}
			x.walkScope(ref.decl.Type, ref.decl.Body, newLocalEnv(), &out, 0)
		}
	}
	if !resolved {
		return out
	}
	for _, lit := range x.boundLits {
		if !x.walkedLits[lit] {
			x.walkScope(lit.Type, lit.Body, newLocalEnv(), &out, 0)
		}
	}
	out.Requests = dedupShapes(out.Requests)
	out.Responses = dedupShapes(out.Responses)
	out.Errors = dedupShapes(out.Errors)
	out.ErrorCodes = dedupSorted(out.ErrorCodes)
	out.Query = dedupSorted(out.Query)
	out.Statuses = dedupSorted(out.Statuses)
	return out
}

func dedupShapes(in []wacShape) []wacShape {
	seen := map[string]bool{}
	var out []wacShape
	for _, s := range in {
		key := s.ID + "|" + strings.Join(s.Fields, ",") + "|" + s.Unresolved
		if !seen[key] {
			seen[key] = true
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return strings.Join(out[i].Fields, ",") < strings.Join(out[j].Fields, ",")
	})
	return out
}

// walkScope 进入一个函数作用域：登记形参类型、收集局部赋值，再遍历函数体。
func (x *shapeExtractor) walkScope(ftype *ast.FuncType, body *ast.BlockStmt, env *localEnv, out *wacRoute, depth int) {
	if body == nil || depth > maxCalleeDepth || x.budget <= 0 {
		return
	}
	if ftype != nil && ftype.Params != nil {
		for _, field := range ftype.Params.List {
			tr := x.typeRefOf(field.Type)
			if isGinContextType(field.Type) {
				tr = typeRef{kind: shapeOpaque, typeName: "Context"}
			}
			for _, name := range field.Names {
				if name.Name != "_" && name.Name != "" {
					env.types[name.Name] = tr
				}
			}
		}
	}
	collectLocals(body, x, env)
	x.walkBody(body, env, out, depth)
}

// collectLocals 预扫函数体：收集赋值与 var 声明（嵌套 funcLit 进入时再收集）。
func collectLocals(body *ast.BlockStmt, x *shapeExtractor, env *localEnv) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			for i, lhs := range stmt.Lhs {
				ident, ok := lhs.(*ast.Ident)
				if !ok || i >= len(stmt.Rhs) || ident.Name == "_" {
					continue
				}
				env.exprs[ident.Name] = stmt.Rhs[i]
				if lit, ok := stmt.Rhs[i].(*ast.FuncLit); ok {
					x.boundLits = append(x.boundLits, lit)
				}
				if str, ok := unquoteStringLit(stmt.Rhs[i]); ok {
					env.stringAssigns[ident.Name] = appendUnique(env.stringAssigns[ident.Name], str)
				}
			}
		case *ast.DeclStmt:
			gen, ok := stmt.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if vs.Type != nil {
						env.types[name.Name] = x.typeRefOf(vs.Type)
					}
					if vs.Values != nil && i < len(vs.Values) {
						env.exprs[name.Name] = vs.Values[i]
					}
				}
			}
		case *ast.RangeStmt:
			tr := x.typeRefOf(stmt.X)
			tr.array = true
			if ident, ok := stmt.Key.(*ast.Ident); ok && ident.Name != "_" {
				env.types[ident.Name] = tr
			}
			if ident, ok := stmt.Value.(*ast.Ident); ok && ident.Name != "_" {
				env.types[ident.Name] = tr
			}
		}
		return true
	})
}

// walkBody 遍历语句：登记请求绑定、query 读取、HTTP 写出与 helper 调用。
func (x *shapeExtractor) walkBody(body *ast.BlockStmt, env *localEnv, out *wacRoute, depth int) {
	ast.Inspect(body, func(n ast.Node) bool {
		if x.budget <= 0 {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			if x.isBoundLit(node) {
				return false // 绑定闭包在调用点按实参绑定走（localClosure）
			}
			inner := env.child()
			env.inheritStringAssignsInto(inner)
			x.walkScope(node.Type, node.Body, inner, out, depth)
			return false
		case *ast.CallExpr:
			x.handleCall(node, env, out, depth)
		}
		return true
	})
}

// calleeName 返回 pkg.Func / recv.Method 的调用名与接收者标识符名。
// 泛型实例化（common.GetX[T](…) 的 Fun 是 IndexExpr）先解包再解析。
func calleeName(call *ast.CallExpr) (recv string, name string, isSelector bool) {
	fun := call.Fun
	if index, ok := fun.(*ast.IndexExpr); ok {
		fun = index.X
	}
	if index, ok := fun.(*ast.IndexListExpr); ok {
		fun = index.X
	}
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if ident, ok := f.X.(*ast.Ident); ok {
			return ident.Name, f.Sel.Name, true
		}
		return "", f.Sel.Name, true
	case *ast.Ident:
		return "", f.Name, false
	}
	return "", "", false
}

// isGinContext 报告接收者标识符是否绑定到 *gin.Context。
func (x *shapeExtractor) isGinContext(name string, env *localEnv) bool {
	tr, known := env.types[name]
	return known && tr.kind == shapeOpaque && tr.typeName == "Context"
}

// handleCall 分发一次调用：gin 上下文方法、common.Api* 信封、同包 helper。
func (x *shapeExtractor) handleCall(call *ast.CallExpr, env *localEnv, out *wacRoute, depth int) {
	x.budget--
	recv, name, isSelector := calleeName(call)
	if isSelector {
		switch {
		case x.isGinContext(recv, env):
			x.handleGinContextCall(name, call, env, out, depth)
		case recv == "common":
			x.handleCommonAPICall(name, call, env, out, depth)
		default:
			if fd, pkg, ok := x.followableSelectorCallee(recv, name, env); ok {
				if !x.walked[fd] && depth < maxCalleeDepth {
					x.walked[fd] = true
					saved := x.pkg
					if pkg != nil {
						x.pkg = pkg
					}
					calleeEnv := newLocalEnv()
					bindCalleeArgs(fd, call, calleeEnv)
					x.walkScope(fd.Type, fd.Body, calleeEnv, out, depth+1)
					x.pkg = saved
				}
				return
			}
			// 跨包方法调用：不跟随。把 gin 上下文交出去的调用必须登记占位。
			if x.passesGinContext(call, env) {
				out.Responses = append(out.Responses, wacShape{ID: kindResponse + ":unfollowed", Unresolved: unresolvedResponse,
					Via: fmt.Sprintf("%s.%s（跨包或方法调用，静态提取不跟随）", recv, name)})
			}
		}
		return
	}
	if lit, isClosure := x.localClosure(name, env); isClosure {
		x.walkedLits[lit] = true
		if depth < maxCalleeDepth {
			calleeEnv := env.child()
			bindClosureArgs(lit.Type, call, calleeEnv)
			x.walkScope(lit.Type, lit.Body, calleeEnv, out, depth+1)
		}
		return
	}
	fd, pkg := x.tree.findFunc(name)
	if fd == nil || fd.Body == nil || depth >= maxCalleeDepth {
		if fd == nil && x.passesGinContext(call, env) {
			via := name + "（找不到声明）"
			if name == "" {
				var buf bytes.Buffer
				_ = printer.Fprint(&buf, token.NewFileSet(), call.Fun)
				via = "匿名调用 " + buf.String() + "（找不到声明）"
			}
			out.Responses = append(out.Responses, wacShape{ID: kindResponse + ":unfollowed", Unresolved: unresolvedResponse,
				Via: via})
		}
		return
	}
	if x.walked[fd] {
		return // 已在调用树里跟随过：不再重复展开，也不当盲区
	}
	x.walked[fd] = true
	saved := x.pkg
	if pkg != nil {
		x.pkg = pkg
	}
	calleeEnv := newLocalEnv()
	bindCalleeArgs(fd, call, calleeEnv)
	x.walkScope(fd.Type, fd.Body, calleeEnv, out, depth+1)
	x.pkg = saved
}

// isBoundLit 报告闭包字面量是否绑定到局部变量。
func (x *shapeExtractor) isBoundLit(lit *ast.FuncLit) bool {
	for _, l := range x.boundLits {
		if l == lit {
			return true
		}
	}
	return false
}

// localClosure 解析局部闭包值（get := func(key string)... 后跟 get("cursor")）。
func (x *shapeExtractor) localClosure(name string, env *localEnv) (*ast.FuncLit, bool) {
	rhs, ok := env.exprs[name]
	if !ok {
		return nil, false
	}
	lit, ok := rhs.(*ast.FuncLit)
	return lit, ok
}

// bindClosureArgs 把调用点实参绑定进闭包形参表达式。
func bindClosureArgs(ftype *ast.FuncType, call *ast.CallExpr, calleeEnv *localEnv) {
	if ftype == nil || ftype.Params == nil {
		return
	}
	var names []string
	for _, field := range ftype.Params.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	for i, arg := range call.Args {
		if i >= len(names) || names[i] == "" || names[i] == "_" {
			continue
		}
		calleeEnv.exprs[names[i]] = arg
	}
}

// followableSelectorCallee 解析选择器调用的被调方：已加载包的包级函数或
// 接收者类型已知的的方法。
func (x *shapeExtractor) followableSelectorCallee(recv, name string, env *localEnv) (*ast.FuncDecl, *srcPackage, bool) {
	if pkg, ok := x.tree.pkgs[recv]; ok && pkg.funcs[name] != nil && pkg.funcs[name].Body != nil {
		return pkg.funcs[name], pkg, true
	}
	if tr, known := env.types[recv]; known && tr.typeName != "" {
		typeName := tr.typeName
		if idx := strings.LastIndex(typeName, "."); idx >= 0 {
			typeName = typeName[idx+1:]
		}
		if fd, pkg := x.tree.findMethod(typeName, name); fd != nil && fd.Body != nil {
			return fd, pkg, true
		}
	}
	return nil, nil, false
}

// bindCalleeArgs 把调用点实参绑定为被调函数的形参表达式：status / message 一类
// 形参沿实参字面量求值，写出状态与消息因此能静态解析。
func bindCalleeArgs(fd *ast.FuncDecl, call *ast.CallExpr, calleeEnv *localEnv) {
	if fd.Type.Params == nil {
		return
	}
	var names []string
	for _, field := range fd.Type.Params.List {
		if len(field.Names) == 0 {
			names = append(names, "") // 匿名形参：跳过
			continue
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	for i, arg := range call.Args {
		if i >= len(names) || names[i] == "" || names[i] == "_" {
			continue
		}
		calleeEnv.exprs[names[i]] = arg
	}
}

// passesGinContext 报告调用是否把 gin 上下文作为实参传出。
func (x *shapeExtractor) passesGinContext(call *ast.CallExpr, env *localEnv) bool {
	for _, arg := range call.Args {
		if ident, ok := arg.(*ast.Ident); ok && x.isGinContext(ident.Name, env) {
			return true
		}
	}
	return false
}

var httpStatusByName = map[string]int{
	"StatusOK": 200, "StatusCreated": 201, "StatusAccepted": 202, "StatusNoContent": 204,
	"StatusMovedPermanently": 301, "StatusFound": 302, "StatusNotModified": 304,
	"StatusTemporaryRedirect": 307, "StatusPermanentRedirect": 308,
	"StatusBadRequest": 400, "StatusUnauthorized": 401, "StatusPaymentRequired": 402,
	"StatusForbidden": 403, "StatusNotFound": 404, "StatusMethodNotAllowed": 405,
	"StatusGone": 410, "StatusPreconditionFailed": 412, "StatusUnsupportedMediaType": 415,
	"StatusUnprocessableEntity": 422, "StatusTooManyRequests": 429,
	"StatusInternalServerError": 500, "StatusNotImplemented": 501, "StatusBadGateway": 502,
	"StatusServiceUnavailable": 503, "StatusGatewayTimeout": 504,
}

// resolveStatus 求写出状态：http.StatusX、整型字面量；经变量传递的记 $status。
func (x *shapeExtractor) resolveStatus(expr ast.Expr, env *localEnv) string {
	switch s := expr.(type) {
	case *ast.SelectorExpr:
		if ident, ok := s.X.(*ast.Ident); ok && ident.Name == "http" {
			if v, ok := httpStatusByName[s.Sel.Name]; ok {
				return strconv.Itoa(v)
			}
		}
	case *ast.BasicLit:
		if s.Kind == token.INT {
			return s.Value
		}
	case *ast.Ident:
		if rhs, ok := env.exprs[s.Name]; ok {
			return x.resolveStatus(rhs, env)
		}
	}
	return unresolvedStatus
}

// handleGinContextCall 处理 *gin.Context 上的读写调用。
func (x *shapeExtractor) handleGinContextCall(method string, call *ast.CallExpr, env *localEnv, out *wacRoute, depth int) {
	switch method {
	case "ShouldBindJSON", "ShouldBind", "ShouldBindUri", "BindJSON", "ShouldBindBodyWith", "ShouldBindQuery", "BindQuery":
		out.Requests = append(out.Requests, x.requestShapeFromBind(call.Args, env, method))
	case "Query", "DefaultQuery", "PostForm", "GetPostForm", "QueryArray", "GetQuery":
		if len(call.Args) > 0 {
			if name := x.literalOrBoundString(call.Args[0], env, 0); name != "" {
				out.Query = append(out.Query, name)
			} else {
				out.Query = append(out.Query, "") // 非字面量：$query
			}
		}
	case "JSON", "IndentedJSON", "SecureJSON", "AsciiJSON", "PureJSON", "AbortWithStatusJSON":
		if len(call.Args) >= 2 {
			x.recordWrite(out, x.resolveStatus(call.Args[0], env), x.evaluateExpr(call.Args[1], env, 0))
		}
	case "Status", "AbortWithStatus":
		if len(call.Args) >= 1 {
			out.Statuses = append(out.Statuses, x.resolveStatus(call.Args[0], env))
		}
	case "Data", "DataFromReader", "String", "XML", "YAML", "Stream", "SSEvent", "Render":
		out.Statuses = append(out.Statuses, unresolvedStatus)
		out.Responses = append(out.Responses, wacShape{ID: kindResponse + ":stream", Unresolved: unresolvedResponse,
			Via: "gin.Context." + method + "（非 JSON 或流式写出，建流后错误由评审按 WAC-404 核对）"})
	}
}

// requestShapeFromBind 从 ShouldBindJSON(&x) 一类调用的实参求请求形状。
func (x *shapeExtractor) requestShapeFromBind(args []ast.Expr, env *localEnv, method string) wacShape {
	id := kindRequest + ":" + method
	if len(args) == 0 {
		return wacShape{ID: id, Unresolved: unresolvedRequest}
	}
	target := args[0]
	for {
		switch t := target.(type) {
		case *ast.StarExpr:
			target = t.X
		case *ast.UnaryExpr:
			if t.Op == token.AND {
				target = t.X
				continue
			}
			goto unwrapped
		case *ast.ParenExpr:
			target = t.X
		default:
			goto unwrapped
		}
	}
unwrapped:
	if lit, ok := target.(*ast.CompositeLit); ok {
		if st, ok := lit.Type.(*ast.StructType); ok {
			v := x.structShape(st, 0)
			v.typeName = "inline"
			return shapeFromVal(id, v, unresolvedRequest)
		}
	}
	if ident, ok := target.(*ast.Ident); ok {
		if tr, known := env.types[ident.Name]; known && tr.structure != nil {
			v := x.shapeFromTypeRef(tr)
			v.via = v.typeName
			return shapeFromVal(id, v, unresolvedRequest)
		}
		if rhs, known := env.exprs[ident.Name]; known {
			return shapeFromVal(id, x.evaluateExpr(rhs, env, 0), unresolvedRequest)
		}
	}
	return wacShape{ID: id, Unresolved: unresolvedRequest, Via: "绑定目标无法静态解析"}
}

// shapeFromVal 把求值结果转成形状；整个形状认不出时用 fallback 占位。
func shapeFromVal(id string, v shapeVal, fallback string) wacShape {
	s := wacShape{ID: id, Keys: dedupKeepOrder(v.keys), Fields: dedupKeepOrder(v.fields), Opaque: v.opaque, Via: v.via}
	switch v.kind {
	case shapeUnresolved:
		s.Unresolved = v.unresolved
		if s.Unresolved == "" {
			s.Unresolved = fallback
		}
	case shapeOpaque:
		s.Opaque = true
	}
	return s
}

func dedupKeepOrder(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// recordWrite 登记一次写出：按状态分派到 Responses / Errors，并收集错误码。
// 状态求不出但形状带 code 键的按错误体处理。
func (x *shapeExtractor) recordWrite(out *wacRoute, status string, body shapeVal) {
	out.Statuses = append(out.Statuses, status)
	isError := status != unresolvedStatus && (strings.HasPrefix(status, "4") || strings.HasPrefix(status, "5"))
	if status == unresolvedStatus && body.kind == shapeObject && body.hasCodeKey {
		isError = true
	}
	idPrefix := kindResponse
	if isError {
		idPrefix = kindError
	}
	shape := shapeFromVal(idPrefix+":"+shapeIDSuffix(body), body, unresolvedResponse)
	if isError {
		out.Errors = append(out.Errors, shape)
		if body.hasCodeKey {
			if len(body.codeValues) > 0 {
				out.ErrorCodes = append(out.ErrorCodes, body.codeValues...)
			} else {
				out.ErrorCodes = append(out.ErrorCodes, "") // $code
			}
		}
		return
	}
	out.Responses = append(out.Responses, shape)
}

func shapeIDSuffix(v shapeVal) string {
	switch v.kind {
	case shapeUnresolved:
		return "unresolved"
	case shapeScalar:
		return "scalar"
	case shapeOpaque:
		if v.typeName != "" {
			return "opaque:" + v.typeName
		}
		return "opaque"
	}
	if v.typeName != "" {
		return v.typeName
	}
	return "map[" + strings.Join(dedupKeepOrder(v.keys), ",") + "]"
}

// handleCommonAPICall 处理 common 包的响应信封 helper。
func (x *shapeExtractor) handleCommonAPICall(name string, call *ast.CallExpr, env *localEnv, out *wacRoute, depth int) {
	switch name {
	case "ApiSuccess", "ApiSuccessT", "ApiSuccessI18n":
		idx := 1
		if name != "ApiSuccess" {
			idx = 2
		}
		body := shapeVal{kind: shapeObject, keys: []string{"success", "message", "data"},
			fields: []string{"success", "message"}, via: "common." + name, typeName: "envelope"}
		if len(call.Args) > idx {
			data := x.evaluateExpr(call.Args[idx], env, 0)
			body.fields = append(body.fields, prefixFields("data", data.fields)...)
			body.opaque = data.opaque
		}
		x.recordWrite(out, "200", body)
	case "ApiError", "ApiErrorMsg", "ApiErrorT":
		body := shapeVal{kind: shapeObject, keys: []string{"success", "message"},
			fields: []string{"success", "message"}, via: "common." + name + "（HTTP 200 + success:false）", typeName: "envelope"}
		x.recordWrite(out, "200", body)
	case "ApiErrorStatus":
		if len(call.Args) < 3 {
			return
		}
		body := shapeVal{kind: shapeObject, keys: []string{"success", "message"},
			fields: []string{"success", "message"}, via: "common.ApiErrorStatus", typeName: "envelope"}
		for i := 3; i < len(call.Args); i++ {
			extra := x.evaluateExpr(call.Args[i], env, 0)
			if extra.kind == shapeObject {
				body.keys = append(body.keys, extra.keys...)
				body.fields = append(body.fields, extra.fields...)
				if extra.hasCodeKey {
					body.hasCodeKey = true
					body.codeValues = append(body.codeValues, extra.codeValues...)
				}
			} else {
				body.opaque = true
			}
		}
		x.recordWrite(out, x.resolveStatus(call.Args[1], env), body)
	}
}

// --- 表达式求值 ---

// evaluateExpr 静态求一个表达式的 JSON 形状。
func (x *shapeExtractor) evaluateExpr(expr ast.Expr, env *localEnv, depth int) shapeVal {
	if x.budget <= 0 {
		return shapeVal{kind: shapeUnresolved, unresolved: unresolvedResponse, via: "提取预算用尽"}
	}
	x.budget--
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return x.evaluateComposite(e, env, depth)
	case *ast.UnaryExpr:
		if e.Op == token.AND || e.Op == token.ARROW {
			return x.evaluateExpr(e.X, env, depth)
		}
	case *ast.ParenExpr:
		return x.evaluateExpr(e.X, env, depth)
	case *ast.BasicLit:
		return shapeVal{kind: shapeScalar}
	case *ast.CallExpr:
		return x.evaluateCallShape(e, env, depth)
	case *ast.Ident:
		return x.evaluateIdent(e, env, depth)
	case *ast.SelectorExpr:
		return x.evaluateSelector(e, env, depth)
	case *ast.TypeAssertExpr:
		return shapeVal{kind: shapeOpaque, via: "类型断言"}
	}
	return shapeVal{kind: shapeOpaque, via: "未建模的表达式"}
}

// evaluateIdent 求标识符：局部变量（沿赋值链）、形参类型、包级常量与变量。
func (x *shapeExtractor) evaluateIdent(e *ast.Ident, env *localEnv, depth int) shapeVal {
	switch e.Name {
	case "_", "nil", "true", "false":
		return shapeVal{kind: shapeScalar}
	}
	if rhs, ok := env.exprs[e.Name]; ok {
		key := "var:" + e.Name
		if x.visiting[key] || depth > maxNestDepth {
			return shapeVal{kind: shapeOpaque, via: e.Name + "（循环赋值或嵌套过深）"}
		}
		x.visiting[key] = true
		v := x.evaluateExpr(rhs, env, depth+1)
		delete(x.visiting, key)
		return v
	}
	if tr, ok := env.types[e.Name]; ok {
		return x.shapeFromTypeRef(tr)
	}
	return x.packageSymbol("", e.Name, env, depth)
}

// evaluateSelector 求 pkg.Name 与 recv.Field 的形状。
func (x *shapeExtractor) evaluateSelector(e *ast.SelectorExpr, env *localEnv, depth int) shapeVal {
	ident, ok := e.X.(*ast.Ident)
	if !ok {
		return shapeVal{kind: shapeOpaque, via: "选择器 " + e.Sel.Name}
	}
	if tr, known := env.types[ident.Name]; known && tr.structure != nil {
		for _, field := range tr.structure.Fields.List {
			for _, n := range field.Names {
				if n.Name == e.Sel.Name {
					v := x.shapeFromTypeRef(x.typeRefOf(field.Type))
					if v.via == "" {
						v.via = ident.Name + "." + e.Sel.Name
					}
					return v
				}
			}
		}
		return shapeVal{kind: shapeOpaque, via: ident.Name + "." + e.Sel.Name}
	}
	if _, isLocal := env.exprs[ident.Name]; isLocal {
		return shapeVal{kind: shapeOpaque, via: ident.Name + "." + e.Sel.Name}
	}
	return x.packageSymbol(ident.Name, e.Sel.Name, env, depth)
}

// packageSymbol 读包级符号：字符串常量、包级变量。
func (x *shapeExtractor) packageSymbol(pkgName, symName string, env *localEnv, depth int) shapeVal {
	for _, pkg := range x.tree.pkgs {
		if pkgName != "" && pkg.name != pkgName {
			continue
		}
		if _, isConst := pkg.consts[symName]; isConst {
			return shapeVal{kind: shapeScalar, typeName: "string"}
		}
		if decl, ok := pkg.varDecls[symName]; ok {
			saved := x.pkg
			x.pkg = pkg
			v := x.evaluateExpr(decl, env, depth+1)
			x.pkg = saved
			return v
		}
		if t, ok := pkg.varTypes[symName]; ok {
			saved := x.pkg
			x.pkg = pkg
			v := x.shapeFromTypeRef(x.typeRefOf(t))
			x.pkg = saved
			return v
		}
		if pkgName != "" {
			break
		}
	}
	display := symName
	if pkgName != "" {
		display = pkgName + "." + symName
	}
	return shapeVal{kind: shapeUnresolved, unresolved: unresolvedResponse, via: "符号 " + display + " 无法静态解析"}
}

// evaluateComposite 求复合字面量：gin.H / map（键值对）与具名/匿名结构体。
func (x *shapeExtractor) evaluateComposite(e *ast.CompositeLit, env *localEnv, depth int) shapeVal {
	switch t := e.Type.(type) {
	case *ast.SelectorExpr:
		if t.Sel.Name == "H" {
			return x.evaluateMapLit(e, env, depth)
		}
		return x.evaluateStructLit(e, x.typeRefOf(t), env)
	case *ast.MapType:
		return x.evaluateMapLit(e, env, depth)
	case *ast.Ident:
		if t.Name == "H" {
			return x.evaluateMapLit(e, env, depth)
		}
		return x.evaluateStructLit(e, x.typeRefOf(t), env)
	case *ast.StructType:
		v := x.structShape(t, 0)
		v.typeName = "inline"
		return v
	case *ast.ArrayType:
		inner := x.shapeFromTypeRef(x.typeRefOf(t.Elt))
		inner.keys = nil
		return inner
	}
	return shapeVal{kind: shapeOpaque, via: "复合字面量"}
}

// evaluateMapLit 求 gin.H{...} / map[string]any{...}：键取字面量，值递归。
func (x *shapeExtractor) evaluateMapLit(e *ast.CompositeLit, env *localEnv, depth int) shapeVal {
	v := shapeVal{kind: shapeObject}
	if depth >= maxNestDepth {
		v.opaque = true
		return v
	}
	for _, elt := range e.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			v.opaque = true
			continue
		}
		key, isKey := "", false
		switch k := kv.Key.(type) {
		case *ast.BasicLit:
			key, isKey = unquoteStringLit(k)
		case *ast.Ident:
			for _, pkg := range x.tree.pkgs {
				if s, isConst := pkg.consts[k.Name]; isConst {
					key, isKey = s, true
					break
				}
			}
			if !isKey {
				key, isKey = k.Name, true
				v.opaque = true
			}
		default:
			v.opaque = true
			continue
		}
		if !isKey || key == "" {
			v.opaque = true
			continue
		}
		v.keys = append(v.keys, key)
		v.fields = append(v.fields, key)
		nested := x.evaluateExpr(kv.Value, env, depth+1)
		switch nested.kind {
		case shapeObject:
			v.fields = append(v.fields, prefixFields(key, nested.fields)...)
			if nested.opaque {
				v.opaque = true
			}
		case shapeOpaque, shapeUnresolved:
			v.fields = append(v.fields, key+"."+unresolvedNested)
			v.opaque = true
		}
		if key == "code" {
			v.hasCodeKey = true
			v.codeValues = x.resolveCodeValues(kv.Value, env)
		}
	}
	return v
}

// literalOrBoundString 求字符串实参：字面量，或沿实参绑定链解析（闭包形参
// key 在调用点绑定字面量）。
func (x *shapeExtractor) literalOrBoundString(expr ast.Expr, env *localEnv, depth int) string {
	if s, ok := unquoteStringLit(expr); ok {
		return s
	}
	ident, ok := expr.(*ast.Ident)
	if !ok || depth > 2 {
		return ""
	}
	if rhs, bound := env.exprs[ident.Name]; bound {
		return x.literalOrBoundString(rhs, env, depth+1)
	}
	for _, pkg := range x.tree.pkgs {
		if s, isConst := pkg.consts[ident.Name]; isConst {
			return s
		}
	}
	return ""
}

// resolveCodeValues 求错误 code 的静态值集合：字符串字面量、变量收到的全部
// 字符串赋值（switch 逐分支赋值）、包级字符串常量；求不出返回 nil（$code）。
func (x *shapeExtractor) resolveCodeValues(expr ast.Expr, env *localEnv) []string {
	switch cv := expr.(type) {
	case *ast.BasicLit:
		if s, ok := unquoteStringLit(cv); ok {
			return []string{s}
		}
	case *ast.Ident:
		if values := env.stringAssigns[cv.Name]; len(values) > 0 {
			return values
		}
		for _, pkg := range x.tree.pkgs {
			if s, isConst := pkg.consts[cv.Name]; isConst {
				return []string{s}
			}
		}
		if rhs, ok := env.exprs[cv.Name]; ok && rhs != expr {
			return x.resolveCodeValues(rhs, env)
		}
	}
	return nil
}

// evaluateStructLit 求结构体字面量：以声明类型为准。
func (x *shapeExtractor) evaluateStructLit(e *ast.CompositeLit, tr typeRef, env *localEnv) shapeVal {
	if tr.structure == nil {
		if tr.array {
			return shapeVal{kind: shapeOpaque, typeName: tr.typeName, via: "数组字面量 " + tr.typeName}
		}
		return shapeVal{kind: shapeOpaque, typeName: tr.typeName, via: "类型未知的结构体字面量"}
	}
	v := x.shapeFromTypeRef(tr)
	for _, elt := range e.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if ident, ok := kv.Key.(*ast.Ident); ok {
				name := wireNameForStructField(tr.structure, ident.Name)
				v.keys = appendUnique(v.keys, name)
				v.fields = appendUnique(v.fields, name)
			}
		}
	}
	return v
}

func wireNameForStructField(st *ast.StructType, goName string) string {
	for _, field := range st.Fields.List {
		for _, n := range field.Names {
			if n.Name == goName {
				if name, _, skip := wireFieldName(field); !skip {
					return name
				}
			}
		}
	}
	return goName
}

func appendUnique(in []string, values ...string) []string {
	for _, v := range values {
		found := false
		for _, s := range in {
			if s == v {
				found = true
				break
			}
		}
		if !found {
			in = append(in, v)
		}
	}
	return in
}

// evaluateCallShape 求调用表达式的返回形状（赋值右侧、写出实参）。
func (x *shapeExtractor) evaluateCallShape(e *ast.CallExpr, env *localEnv, depth int) shapeVal {
	recv, name, isSelector := calleeName(e)
	if isSelector {
		switch {
		case recv == "common":
			switch name {
			case "ApiSuccess", "ApiSuccessT", "ApiSuccessI18n", "ApiError", "ApiErrorMsg", "ApiErrorT", "ApiErrorStatus":
				return shapeVal{kind: shapeScalar}
			}
			return shapeVal{kind: shapeOpaque, via: "common." + name}
		case x.isGinContext(recv, env):
			return shapeVal{kind: shapeOpaque, via: "gin.Context." + name}
		}
		if tr, known := env.types[recv]; known && tr.typeName != "" && tr.kind == shapeObject {
			if fd, pkg := x.tree.findMethod(tr.typeName, name); fd != nil && fd.Type.Results != nil && len(fd.Type.Results.List) > 0 {
				saved := x.pkg
				if pkg != nil {
					x.pkg = pkg
				}
				v := x.returnShapeOf(fd, env, depth)
				x.pkg = saved
				return v
			}
		}
		if pkg, ok := x.tree.pkgs[recv]; ok {
			if fd, ok := pkg.funcs[name]; ok && fd.Type.Results != nil && len(fd.Type.Results.List) > 0 {
				saved := x.pkg
				x.pkg = pkg
				v := x.returnShapeOf(fd, env, depth)
				x.pkg = saved
				return v
			}
		}
		return shapeVal{kind: shapeOpaque, via: recv + "." + name}
	}
	if isBasicTypeIdent(name) { // int64(x)、string(x) 一类转换
		return shapeVal{kind: shapeScalar, typeName: name}
	}
	fd, pkg := x.tree.findFunc(name)
	if fd != nil && fd.Type.Results != nil && len(fd.Type.Results.List) > 0 {
		saved := x.pkg
		if pkg != nil {
			x.pkg = pkg
		}
		v := x.returnShapeOf(fd, env, depth)
		x.pkg = saved
		return v
	}
	return shapeVal{kind: shapeOpaque, via: name}
}

// returnShapeOf 求函数返回值形状：返回类型是具名结构体时按声明展开；返回 gin.H
// 时取函数体里 return 的字面量求值。
func (x *shapeExtractor) returnShapeOf(fd *ast.FuncDecl, env *localEnv, depth int) shapeVal {
	result := fd.Type.Results.List[0].Type
	if sel, ok := result.(*ast.SelectorExpr); ok && sel.Sel.Name == "H" && fd.Body != nil && depth < maxNestDepth {
		merged := shapeVal{kind: shapeObject, via: fd.Name.Name}
		calleeEnv := newLocalEnv()
		x.walkScopeTypeOnly(fd.Type, calleeEnv)
		collectLocals(fd.Body, x, calleeEnv)
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || len(ret.Results) == 0 {
				return true
			}
			v := x.evaluateExpr(ret.Results[0], calleeEnv, depth+1)
			merged.keys = appendUnique(merged.keys, v.keys...)
			merged.fields = appendUnique(merged.fields, v.fields...)
			merged.opaque = merged.opaque || v.opaque
			if v.hasCodeKey {
				merged.hasCodeKey = true
				merged.codeValues = appendUnique(merged.codeValues, v.codeValues...)
			}
			return true
		})
		return merged
	}
	if star, ok := result.(*ast.StarExpr); ok {
		result = star.X
	}
	if _, isMap := result.(*ast.MapType); isMap {
		return shapeVal{kind: shapeUnresolved, unresolved: unresolvedResponse, via: "helper 返回 map"}
	}
	return x.shapeFromTypeRef(x.typeRefOf(result))
}

// walkScopeTypeOnly 只登记形参类型（不遍历函数体）。
func (x *shapeExtractor) walkScopeTypeOnly(ftype *ast.FuncType, env *localEnv) {
	if ftype == nil || ftype.Params == nil {
		return
	}
	for _, field := range ftype.Params.List {
		tr := x.typeRefOf(field.Type)
		if isGinContextType(field.Type) {
			tr = typeRef{kind: shapeOpaque, typeName: "Context"}
		}
		for _, name := range field.Names {
			if name.Name != "_" && name.Name != "" {
				env.types[name.Name] = tr
			}
		}
	}
}

// TestWACShapesArrayElementFieldsAreExtracted 复审 P1 回归负例：切片元素结构体
// 的字段必须展开为「字段.元素字段」（此前 []Struct 被静默丢弃，元素 snake_case
// 字段逃过 WAC-301）；不可展开的元素类型（[]map[string]any）必须置 opaque 产生
// $nested 占位，不静默跳过。
func TestWACShapesArrayElementFieldsAreExtracted(t *testing.T) {
	src := `package p

type Inner struct {
	UserID string ` + "`json:\"user_id\"`" + `
	Tag    string ` + "`json:\"tag\"`" + `
}

type Outer struct {
	Items  []Inner          ` + "`json:\"items\"`" + `
	Single Inner            ` + "`json:\"single\"`" + `
	Extra  []map[string]any ` + "`json:\"extra\"`" + `
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, 0)
	require.NoError(t, err)
	pkg := &srcPackage{
		name: "p", dir: ".", fset: fset, files: []*ast.File{file},
		funcs: map[string]*ast.FuncDecl{}, methods: map[string]map[string]*ast.FuncDecl{},
		structs: map[string]*ast.StructType{}, consts: map[string]string{},
		varDecls: map[string]ast.Expr{}, varTypes: map[string]ast.Expr{},
	}
	tree := &repoTree{pkgs: map[string]*srcPackage{}}
	tree.indexPackage(pkg)
	tree.pkgs["p"] = pkg
	require.Contains(t, pkg.structs, "Outer", "fixture 解析后必须索引到 Outer")
	x := &shapeExtractor{tree: tree, pkg: pkg, budget: maxBudget, visiting: map[string]bool{}}
	shape := x.structShape(pkg.structs["Outer"], 0)

	require.Contains(t, shape.fields, "items.user_id", "切片元素 snake_case 字段必须展开（回归：曾整组静默丢失）")
	require.Contains(t, shape.fields, "items.tag", "切片元素合规字段也要展开")
	require.Contains(t, shape.fields, "items", "数组键本身保留")
	require.Contains(t, shape.fields, "single.user_id", "非切片结构体字段照常展开")
	require.True(t, shape.opaque, "[]map[string]any 元素不可展开必须置 opaque")

	route := wacRoute{Method: "GET", Path: "/api/real/array"}
	route.Responses = append(route.Responses, shapeFromVal(kindResponse+":body", shape, unresolvedResponse))
	violations := checkWAC([]wacRoute{route})
	items := map[string]bool{}
	for _, v := range violations {
		require.Equal(t, "WAC-301", v.Rule)
		items[v.Item] = true
	}
	require.True(t, items["response:body.items.user_id"], "数组元素 snake_case 必须报 WAC-301")
	require.NotContains(t, items, "response:body.items.tag", "数组元素合规字段不报")
	require.NotContains(t, items, "response:body.items", "数组键本身是合法 camelCase，不报")
	require.Contains(t, items, "response:body.single.user_id", "非切片结构体元素 snake_case 同样报出")
	require.Contains(t, items, "response:body.$nested", "opaque 形状产生 $nested 占位（fail-closed）")
}
