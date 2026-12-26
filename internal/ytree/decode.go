package ytree

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// Unmarshaler lets a type decode itself from a node.
type Unmarshaler interface {
	UnmarshalYTree(n *Node) error
}

var (
	nodeType = reflect.TypeFor[*Node]()
	posType  = reflect.TypeFor[Pos]()
	unmType  = reflect.TypeFor[Unmarshaler]()
)

// Decode decodes n into v (a pointer). Struct fields use the json tag name;
// unknown map keys are an error. A field tagged `ytree:"pos"` receives the node position.
func Decode(n *Node, v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("ytree.Decode: need a non-nil pointer, got %T", v)
	}
	return decode(n, rv.Elem(), nil)
}

func decode(n *Node, v reflect.Value, path []string) error {
	if v.Type() == nodeType {
		v.Set(reflect.ValueOf(n))
		return nil
	}
	if n == nil {
		n = NewNull()
	}
	if v.CanAddr() && v.Addr().Type().Implements(unmType) {
		return v.Addr().Interface().(Unmarshaler).UnmarshalYTree(n)
	}
	switch v.Kind() {
	case reflect.Pointer:
		if n.IsNull() {
			v.Set(reflect.Zero(v.Type()))
			return nil
		}
		nv := reflect.New(v.Type().Elem())
		if err := decode(n, nv.Elem(), path); err != nil {
			return err
		}
		v.Set(nv)
		return nil
	case reflect.Interface:
		if n.IsNull() {
			return nil
		}
		v.Set(reflect.ValueOf(n.Plain()))
		return nil
	case reflect.Struct:
		return decodeStruct(n, v, path)
	case reflect.Map:
		if n.IsNull() {
			return nil
		}
		if !n.IsMap() {
			return typeErr(n, path, "map")
		}
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		for _, e := range n.Entries {
			ev := reflect.New(v.Type().Elem()).Elem()
			if err := decode(e.Value, ev, append(path, e.Key)); err != nil {
				return err
			}
			v.SetMapIndex(reflect.ValueOf(e.Key).Convert(v.Type().Key()), ev)
		}
		return nil
	case reflect.Slice:
		if n.IsNull() {
			return nil
		}
		if !n.IsSeq() {
			return typeErr(n, path, "list")
		}
		s := reflect.MakeSlice(v.Type(), len(n.Items), len(n.Items))
		for i, it := range n.Items {
			if err := decode(it, s.Index(i), append(path, strconv.Itoa(i))); err != nil {
				return err
			}
		}
		v.Set(s)
		return nil
	case reflect.String:
		if n.IsNull() {
			v.SetString("")
			return nil
		}
		if !n.IsScalar() {
			return typeErr(n, path, "string")
		}
		v.SetString(n.Value)
		return nil
	case reflect.Bool:
		if !n.IsScalar() || n.Type != BoolType {
			return typeErr(n, path, "true or false")
		}
		v.SetBool(n.Value == "true")
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if !n.IsScalar() || n.Type != IntType {
			return typeErr(n, path, "integer")
		}
		i, err := strconv.ParseInt(n.Value, 10, 64)
		if err != nil {
			return Errorf(n.Pos, "%s: %v", JoinPath(path), err)
		}
		v.SetInt(i)
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if !n.IsScalar() || n.Type != IntType {
			return typeErr(n, path, "integer")
		}
		i, err := strconv.ParseUint(n.Value, 10, 64)
		if err != nil {
			return Errorf(n.Pos, "%s: %v", JoinPath(path), err)
		}
		v.SetUint(i)
		return nil
	case reflect.Float32, reflect.Float64:
		if !n.IsScalar() || (n.Type != IntType && n.Type != FloatType) {
			return typeErr(n, path, "number")
		}
		f, err := strconv.ParseFloat(n.Value, 64)
		if err != nil {
			return Errorf(n.Pos, "%s: %v", JoinPath(path), err)
		}
		v.SetFloat(f)
		return nil
	}
	return Errorf(n.Pos, "%s: cannot decode into %s", JoinPath(path), v.Type())
}

func typeErr(n *Node, path []string, want string) error {
	where := JoinPath(path)
	if where == "" {
		where = "value"
	}
	return Errorf(n.Pos, "%s: expected %s, got %s", where, want, n.KindName())
}

type fieldInfo struct {
	name  string
	index []int
}

func structFields(t reflect.Type) (fields map[string]fieldInfo, posField []int, order []string) {
	fields = map[string]fieldInfo{}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Tag.Get("ytree") == "pos" && f.Type == posType {
			posField = f.Index
			continue
		}
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			sub, _, subOrder := structFields(f.Type)
			for _, k := range subOrder {
				fi := sub[k]
				fields[k] = fieldInfo{name: k, index: append(append([]int(nil), f.Index...), fi.index...)}
				order = append(order, k)
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		fields[name] = fieldInfo{name: name, index: f.Index}
		order = append(order, name)
	}
	return fields, posField, order
}

func decodeStruct(n *Node, v reflect.Value, path []string) error {
	fields, posField, order := structFields(v.Type())
	if posField != nil {
		v.FieldByIndex(posField).Set(reflect.ValueOf(n.Pos))
	}
	if n.IsNull() {
		return nil
	}
	if !n.IsMap() {
		return typeErr(n, path, "map")
	}
	for _, e := range n.Entries {
		fi, ok := fields[e.Key]
		if !ok {
			return Errorf(e.KeyPos, "%s: unknown key %q (allowed: %s)", pathOrTop(path), e.Key, strings.Join(sortedCopy(order), ", "))
		}
		if err := decode(e.Value, v.FieldByIndex(fi.index), append(path, e.Key)); err != nil {
			return err
		}
	}
	return nil
}

func pathOrTop(path []string) string {
	if len(path) == 0 {
		return "top level"
	}
	return JoinPath(path)
}

func sortedCopy(s []string) []string {
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}

// StructKeys returns the allowed keys of a struct type, in declaration order.
func StructKeys(v any) []string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	_, _, order := structFields(t)
	return order
}
