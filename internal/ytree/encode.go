package ytree

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Marshaler lets a type encode itself.
type Marshaler interface {
	MarshalYTree() *Node
}

var marType = reflect.TypeFor[Marshaler]()

// FromValue converts a Go value to a tree. Struct fields keep declaration
// order and honour json tags with omitempty and omitzero; map keys are sorted.
func FromValue(v any) *Node {
	return fromValue(reflect.ValueOf(v))
}

func fromValue(v reflect.Value) *Node {
	if !v.IsValid() {
		return NewNull()
	}
	if v.Type().Implements(marType) {
		if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
			return NewNull()
		}
		return v.Interface().(Marshaler).MarshalYTree()
	}
	if v.Type() == nodeType {
		if v.IsNil() {
			return NewNull()
		}
		return v.Interface().(*Node).Clone()
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return NewNull()
		}
		return fromValue(v.Elem())
	case reflect.Struct:
		n := NewMap()
		encodeStruct(n, v)
		return n
	case reflect.Map:
		n := NewMap()
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j]) })
		for _, k := range keys {
			n.Entries = append(n.Entries, &Entry{Key: fmt.Sprint(k), Value: fromValue(v.MapIndex(k))})
		}
		return n
	case reflect.Slice, reflect.Array:
		n := NewSeq()
		for i := range v.Len() {
			n.Items = append(n.Items, fromValue(v.Index(i)))
		}
		return n
	case reflect.String:
		return NewString(v.String())
	case reflect.Bool:
		return NewBool(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return NewInt(v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return NewInt(int64(v.Uint())) //nolint:gosec // values are small counters
	case reflect.Float32, reflect.Float64:
		return NewFloat(v.Float())
	}
	return NewString(fmt.Sprint(v.Interface()))
}

func encodeStruct(n *Node, v reflect.Value) {
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() || f.Tag.Get("ytree") == "pos" {
			continue
		}
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		fv := v.Field(i)
		if f.Anonymous && name == "" {
			if fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					continue
				}
				fv = fv.Elem()
			}
			encodeStruct(n, fv)
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		if strings.Contains(opts, "omitempty") && isEmpty(fv) || strings.Contains(opts, "omitzero") && fv.IsZero() {
			continue
		}
		n.Entries = append(n.Entries, &Entry{Key: name, Value: fromValue(fv)})
	}
}

func isEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return v.IsNil()
	case reflect.Map, reflect.Slice, reflect.String, reflect.Array:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Struct:
		return v.IsZero()
	}
	return false
}
