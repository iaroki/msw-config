package ytree

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"github.com/goccy/go-yaml/token"
)

// Parse reads a single-document YAML file. Duplicate keys are an error.
func Parse(file string, data []byte) (*Node, error) {
	f, err := parser.ParseBytes(data, parser.ParseComments, parser.AllowDuplicateMapKey())
	if err != nil {
		return nil, fmt.Errorf("%s: %s", file, strings.TrimSpace(err.Error()))
	}
	var docs []*ast.DocumentNode
	for _, d := range f.Docs {
		if d.Body == nil {
			continue
		}
		if _, ok := d.Body.(*ast.CommentGroupNode); ok {
			continue
		}
		docs = append(docs, d)
	}
	if len(docs) == 0 {
		return NewNull(), nil
	}
	if len(docs) > 1 {
		return nil, fmt.Errorf("%s: multiple YAML documents are not supported", file)
	}
	p := &conv{file: file, anchors: map[string]*Node{}}
	return p.node(docs[0].Body)
}

type conv struct {
	file    string
	anchors map[string]*Node
}

func (c *conv) pos(t *token.Token) Pos {
	if t == nil || t.Position == nil {
		return Pos{File: c.file}
	}
	return Pos{File: c.file, Line: t.Position.Line, Col: t.Position.Column}
}

func (c *conv) node(an ast.Node) (*Node, error) {
	if an == nil {
		return NewNull(), nil
	}
	switch v := an.(type) {
	case *ast.MappingNode:
		n := &Node{Kind: MapKind, Flow: v.IsFlowStyle, Pos: c.pos(v.GetToken())}
		if len(v.Values) > 0 {
			n.Pos = c.pos(v.Values[0].Key.GetToken())
		}
		seen := map[string]Pos{}
		for _, mv := range v.Values {
			if err := c.mapValue(n, mv, seen); err != nil {
				return nil, err
			}
		}
		return n, nil
	case *ast.MappingValueNode:
		n := &Node{Kind: MapKind, Pos: c.pos(v.Key.GetToken())}
		if err := c.mapValue(n, v, map[string]Pos{}); err != nil {
			return nil, err
		}
		return n, nil
	case *ast.SequenceNode:
		n := &Node{Kind: SeqKind, Flow: v.IsFlowStyle, Pos: c.pos(v.GetToken())}
		for _, it := range v.Values {
			child, err := c.node(it)
			if err != nil {
				return nil, err
			}
			n.Items = append(n.Items, child)
		}
		return n, nil
	case *ast.StringNode:
		t := v.GetToken()
		quoted := t != nil && (t.Type == token.DoubleQuoteType || t.Type == token.SingleQuoteType)
		return &Node{Kind: ScalarKind, Type: StringType, Value: v.Value, Quoted: quoted, Pos: c.pos(t)}, nil
	case *ast.LiteralNode:
		s := ""
		if v.Value != nil {
			s = v.Value.Value
		}
		return &Node{Kind: ScalarKind, Type: StringType, Value: s, Pos: c.pos(v.Start)}, nil
	case *ast.IntegerNode:
		t := v.GetToken()
		var s string
		switch x := v.Value.(type) {
		case int64:
			s = strconv.FormatInt(x, 10)
		case uint64:
			s = strconv.FormatUint(x, 10)
		default:
			s = fmt.Sprint(x)
		}
		n := &Node{Kind: ScalarKind, Type: IntType, Value: s, Pos: c.pos(t)}
		if t != nil && strings.HasPrefix(strings.TrimLeft(t.Value, "+-"), "0") && len(strings.TrimLeft(t.Value, "+-")) > 1 {
			// Octal-looking ints keep their source text so "mode: 0644" can be rejected with a hint.
			n.Value = t.Value
			n.Type = StringType
			n.Octal = true
		}
		return n, nil
	case *ast.FloatNode:
		t := v.GetToken()
		text := strconv.FormatFloat(v.Value, 'g', -1, 64)
		if t != nil {
			text = t.Value
		}
		return &Node{Kind: ScalarKind, Type: FloatType, Value: text, Pos: c.pos(t)}, nil
	case *ast.BoolNode:
		t := v.GetToken()
		text := strconv.FormatBool(v.Value)
		if t != nil && t.Value != text {
			return nil, Errorf(c.pos(t), "boolean %q must be written as %s", t.Value, text)
		}
		return &Node{Kind: ScalarKind, Type: BoolType, Value: text, Pos: c.pos(t)}, nil
	case *ast.NullNode:
		return &Node{Kind: NullKind, Type: NullType, Pos: c.pos(v.GetToken())}, nil
	case *ast.InfinityNode, *ast.NanNode:
		t := v.GetToken()
		return &Node{Kind: ScalarKind, Type: FloatType, Value: t.Value, Pos: c.pos(t)}, nil
	case *ast.AnchorNode:
		child, err := c.node(v.Value)
		if err != nil {
			return nil, err
		}
		c.anchors[v.Name.String()] = child
		return child, nil
	case *ast.AliasNode:
		name := v.Value.String()
		a, ok := c.anchors[name]
		if !ok {
			return nil, Errorf(c.pos(v.GetToken()), "unknown alias *%s", name)
		}
		return a.Clone(), nil
	case *ast.TagNode:
		child, err := c.node(v.Value)
		if err != nil {
			return nil, err
		}
		if v.Start != nil && v.Start.Value == "!!str" && child.IsScalar() {
			child.Type = StringType
			child.Quoted = true
		}
		return child, nil
	case *ast.CommentGroupNode:
		return NewNull(), nil
	case *ast.DocumentNode:
		return c.node(v.Body)
	}
	return nil, Errorf(c.pos(an.GetToken()), "unsupported YAML construct %T", an)
}

func (c *conv) mapValue(n *Node, mv *ast.MappingValueNode, seen map[string]Pos) error {
	if mv.Key.IsMergeKey() {
		return Errorf(c.pos(mv.Key.GetToken()), "merge keys (<<) are not supported")
	}
	key, err := c.key(mv.Key)
	if err != nil {
		return err
	}
	kp := c.pos(mv.Key.GetToken())
	if prev, ok := seen[key]; ok {
		return Errorf(kp, "duplicate key %q (first defined at line %d)", key, prev.Line)
	}
	seen[key] = kp
	val, err := c.node(mv.Value)
	if err != nil {
		return err
	}
	if val.Kind == NullKind && val.Pos.Line == 0 {
		val.Pos = kp
	}
	n.Entries = append(n.Entries, &Entry{Key: key, KeyPos: kp, Value: val})
	return nil
}

func (c *conv) key(k ast.MapKeyNode) (string, error) {
	switch v := ast.Node(k).(type) {
	case *ast.StringNode:
		return v.Value, nil
	case *ast.MappingKeyNode:
		if inner, ok := v.Value.(ast.MapKeyNode); ok {
			return c.key(inner)
		}
	case ast.ScalarNode:
		t := v.GetToken()
		if t != nil {
			return t.Value, nil
		}
		return fmt.Sprint(v.GetValue()), nil
	}
	return "", Errorf(c.pos(k.GetToken()), "complex map keys are not supported")
}
