package dba

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx/reflectx"
)

// RenderCtx is the rendering context: the output port for pipes and macros.
type RenderCtx interface {
	// Bind binds a value: a Node is rendered inline (arguments as subtrees),
	// any other value writes a placeholder and collects the argument.
	// This is the single implementation point of the "arguments as subtrees"
	// invariant — pipes always route argument values through Bind.
	Bind(v any) error
	// Render renders a Node sub-fragment inline, recursively, using that
	// Node's own Args.
	Render(n Node) error
	// WriteString writes raw SQL text.
	WriteString(s string)
	// QuoteIdent writes a dialect-quoted identifier.
	QuoteIdent(s string)
	// Resolve resolves macro content as an argument key (positional or named);
	// pipes call it as needed.
	Resolve(key string) (any, error)
}

// Pipe is a pipe: the interpreter of macro content.
//
// A pipe receives the literal macro content (e.g. "1" for #{1|pipe}, "users"
// for @{users}) and decides what to do with it: use the literal as-is (ident),
// or turn it into an argument via ctx.Resolve (bind/raw/expand). User pipes are
// free to choose — that freedom is the whole point.
// Built-ins: bind/expand/raw/quote/literalquote; register your own with
// RegisterPipe.
type Pipe func(ctx RenderCtx, content string) error

// ── 内置管道 ─────────────────────────────────────────────

func pipeBind(ctx RenderCtx, content string) error {
	v, err := ctx.Resolve(content)
	if err != nil {
		return err
	}
	return ctx.Bind(v)
}

// pipeExpand 展开 slice/array 为独立占位符:
//
//	q.Add("WHERE id IN (#{1|expand})", []int{1, 2}) → IN ($1, $2)
//
// 空切片展开为 0 个参数 (如 `IN ()`), 由数据库报语法错误, 框架不拦截。
// []byte 同样逐字节展开 (显式意图自担)。
func pipeExpand(ctx RenderCtx, content string) error {
	v, err := ctx.Resolve(content)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return fmt.Errorf("dba: expand pipe requires slice or array, got %T", v)
	}
	for i := 0; i < rv.Len(); i++ {
		if i > 0 {
			ctx.WriteString(", ")
		}
		if err := ctx.Bind(rv.Index(i).Interface()); err != nil {
			return err
		}
	}
	return nil
}

// pipeRaw 原始文本注入 (调用者负责安全):
//
//	q.Add("WHERE created_at > #{1|raw}", "NOW()")
//
// Node 参数内联渲染 (它是 SQL 文本 + 参数); 普通值原样写文本。
func pipeRaw(ctx RenderCtx, content string) error {
	v, err := ctx.Resolve(content)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("dba: raw pipe requires non-nil value")
	}
	if n, ok := v.(Node); ok {
		return ctx.Render(n)
	}
	ctx.WriteString(fmt.Sprintf("%v", v))
	return nil
}

// pipeQuote 参数版: 内容为参数 key, 对参数值 quote (动态标识符场景):
//
//	q.Add("SELECT #{1|quote} FROM t", "name")
func pipeQuote(ctx RenderCtx, content string) error {
	v, err := ctx.Resolve(content)
	if err != nil {
		return err
	}
	if v == nil {
		return fmt.Errorf("dba: quote pipe requires non-nil value")
	}
	ctx.QuoteIdent(fmt.Sprintf("%v", v))
	return nil
}

// pipeLiteralQuote 字面量版: 内容即标识符名 (@{users} 场景, 不需要参数)。
func pipeLiteralQuote(ctx RenderCtx, content string) error {
	if content == "" {
		return fmt.Errorf("dba: literalquote pipe requires non-empty identifier")
	}
	ctx.QuoteIdent(content)
	return nil
}

// defaultPipes 内置管道集 (New 时初始化到实例)。
var defaultPipes = map[string]Pipe{
	"bind":         pipeBind,
	"expand":       pipeExpand,
	"raw":          pipeRaw,
	"quote":        pipeQuote,        // 参数版 (动态标识符: #{1|quote})
	"literalquote": pipeLiteralQuote, // 字面量版 (@{users}: 内容即标识符)
}

// defaultMacros 宏表: 前缀 → 默认管道 (内容可带 |pipe 覆盖)。
// '#' 只是默认 bind 的普通宏; '$' 为保留前缀 (结构层, 不进表)。
var defaultMacros = map[byte]string{
	'#': "bind",         // #{1} → bind
	'@': "literalquote", // @{users} → 字面量 quote (内容即标识符名)
	'!': "raw",          // !{1} → raw (参数)
}

// ── 注册 API (copy-on-write, 无并发问题) ─────────────────

// RegisterPipe registers a custom pipe and returns a new builder:
//
//	q := db.RegisterPipe("upper", func(ctx RenderCtx, content string) error {
//		v, err := ctx.Resolve(content)
//		if err != nil {
//			return err
//		}
//		return ctx.Bind(strings.ToUpper(fmt.Sprint(v))) // Bind: Node inlines, plain values become placeholders
//	})
//	q.Add("WHERE name = #{1|upper}", "bob") → $1 = "BOB"
func (d *SQL) RegisterPipe(name string, fn Pipe) *SQL {
	clone := d.copy()
	if name == "" {
		clone.err = fmt.Errorf("dba: pipe name must not be empty")
		return clone
	}
	clone.pipes = maps.Clone(d.pipes)
	clone.pipes[name] = fn
	return clone
}

// RegisterMacro registers a macro alias (prefix → pipe name) and returns a new
// builder:
//
//	q := db.RegisterMacro('^', "upper")
//	q.Add("WHERE name = ^{1}", "bob") → equivalent to #{1|upper}
//
// '#' and '$' are reserved prefixes and cannot be registered; the pipe name may
// point at a pipe that is not registered yet (the error surfaces at render
// time).
func (d *SQL) RegisterMacro(prefix byte, pipe string) *SQL {
	clone := d.copy()
	clone.macros = maps.Clone(d.macros)
	switch {
	case prefix == '#' || prefix == '$':
		clone.err = fmt.Errorf("dba: macro prefix %c is reserved", prefix)
	case prefix < 33 || prefix > 126:
		clone.err = fmt.Errorf("dba: macro prefix must be printable ASCII")
	default:
		clone.macros[prefix] = pipe
	}
	return clone
}

// buildRenderCtx build 侧 RenderCtx 实现。
type buildRenderCtx struct {
	d     *SQL            // 回指: Render 需要 macros/pipes/varNodes
	sb    strings.Builder // 输出
	out   []any           // finalArgs 绑定参数
	n     int             // argCount 占位符序号
	args  []any           // 当前渲染参数列表 (renderText 入口更新, 递归时变化)
	depth int             // 递归深度 (防循环/栈溢出)
}

// Bind implements RenderCtx: a Node is inlined, any other value writes a
// placeholder.
func (w *buildRenderCtx) Bind(v any) error {
	switch n := v.(type) {
	case Node:
		return w.Render(n)
	case *Node: // 宽容: 从结构体字段取出的指针
		if n == nil {
			w.addParam(nil) // nil 指针 = SQL NULL 的自然语义
			return nil
		}
		return w.Render(*n)
	}
	w.addParam(v)
	return nil
}

// Render implements RenderCtx: renders a Node subtree inline.
func (w *buildRenderCtx) Render(n Node) error {
	if n.Text == "" && len(n.Args) == 0 {
		return errors.New("dba: empty Node fragment")
	}
	return w.d.renderText(w, n.Text, n.Args)
}

func (w *buildRenderCtx) addParam(v any) {
	w.n++
	w.sb.WriteString(w.d.formatter(w.n))
	w.out = append(w.out, v)
}

func (w *buildRenderCtx) WriteString(s string) {
	w.sb.WriteString(s)
}

func (w *buildRenderCtx) QuoteIdent(s string) {
	w.sb.WriteString(w.d.quoter(s))
}

func (w *buildRenderCtx) Resolve(key string) (any, error) {
	return resolveArg(w.args, key)
}

func resolveArg(args []any, content string) (any, error) {
	if idx, err := strconv.Atoi(content); err == nil {
		if idx < 1 || idx > len(args) {
			return nil, fmt.Errorf("dba: index %d out of bounds", idx)
		}
		return args[idx-1], nil
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("dba: no args")
	}
	return extractNamedArg(args[len(args)-1], content)
}

var mapper = reflectx.NewMapperFunc("db", strings.ToLower)

func extractNamedArg(src any, name string) (any, error) {
	rv := reflect.ValueOf(src)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return nil, fmt.Errorf("dba: named args source is nil pointer")
		}
		rv = rv.Elem()
	}

	if rv.Kind() == reflect.Map {
		if rv.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("dba: map key must be string")
		}
		val := rv.MapIndex(reflect.ValueOf(name))
		if !val.IsValid() {
			return nil, fmt.Errorf("dba: named arg '%s' not found in map", name)
		}
		return val.Interface(), nil
	}

	if rv.Kind() == reflect.Struct {
		fm := mapper.TypeMap(rv.Type())
		fi := fm.GetByPath(name)
		if fi == nil {
			return nil, fmt.Errorf("dba: field '%s' not found in struct", name)
		}
		return reflectx.FieldByIndexesReadOnly(rv, fi.Index).Interface(), nil
	}

	return nil, fmt.Errorf("dba: named args source must be struct or map")
}
