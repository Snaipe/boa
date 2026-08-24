// Copyright 2022 Franklin "Snaipe" Mathieu.
//
// Use of this source code is governed by the MIT license that can be
// found in the LICENSE file.

package reflectutil

import (
	stdenc "encoding"
	"fmt"
	"go/constant"
	"math/big"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"snai.pe/boa/encoding"
	"snai.pe/boa/syntax"
)

type Unmarshaler interface {
	UnmarshalValue(val reflect.Value, node syntax.Value) (bool, error)
}

type UnmarshalFunc func(val reflect.Value, node syntax.Value) (bool, error)

// isHashable reports whether v can be used as a Go map key.
func isHashable(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map, reflect.Func:
		return false
	case reflect.Interface:
		if v.IsNil() {
			return true
		}
		return isHashable(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !isHashable(v.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if !isHashable(v.Index(i)) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

// resolveAlias follows alias chains and returns the first non-alias value.
func resolveAlias(v syntax.Value) syntax.Value {
	for {
		if a, ok := v.(*syntax.Alias); ok {
			v = a.Target
		} else {
			return v
		}
	}
}

func Unmarshal(val reflect.Value, node syntax.Value, convention encoding.NamingConvention, merge bool, unmarshaler Unmarshaler) error {
	ctx := unmarshalContext{
		merge:        merge,
		sliceOffsets: make(map[string]int),
	}
	_, err := unmarshal(val, node, convention, nil, merge, &ctx, unmarshaler)
	return err
}

type unmarshalContext struct {
	merge        bool
	sliceOffsets map[string]int
}

func unmarshal(val reflect.Value, node syntax.Value, convention encoding.NamingConvention, path []string, merge bool, ctx *unmarshalContext, unmarshaler Unmarshaler) (reflect.Value, error) {
	// Transparently resolve YAML aliases to their target values.
	if alias, ok := node.(*syntax.Alias); ok {
		return unmarshal(val, alias.Target, convention, path, merge, ctx, unmarshaler)
	}

	typ := val.Type()

	target := func() string {
		if len(path) == 0 {
			return val.Type().String()
		}
		return strings.Join(path, "")
	}

	newErr := func(err error) error {
		if err == nil {
			return nil
		}
		return &encoding.LoadError{Cursor: node.Base().Position, Target: target(), Err: err}
	}

	// Allow format-specific map pre-processing (e.g. YAML merge key expansion).
	if mapNode, ok := node.(*syntax.Map); ok {
		if pp, ok := unmarshaler.(MapPreprocessor); ok {
			var err error
			mapNode, err = pp.PreprocessMap(mapNode)
			if err != nil {
				return val, newErr(err)
			}
			node = mapNode
		}
	}

	newNodeErr := func(exp string) error {
		return newErr(fmt.Errorf("config has %T, but expected %v instead", node, exp))
	}

	var toValue func(node syntax.Value, path []string) (reflect.Value, error)
	toValue = func(node syntax.Value, path []string) (reflect.Value, error) {
		var (
			rval    reflect.Value
			recurse bool
		)
		switch n := node.(type) {
		case *syntax.Bool:
			out := n.Value
			rval = reflect.ValueOf(&out).Elem()
		case *syntax.String:
			out := n.Value
			rval = reflect.ValueOf(&out).Elem()
		case *syntax.Nil:
			var out interface{}
			rval = reflect.ValueOf(&out).Elem()
		case *syntax.Number:
			switch out := n.Value.(type) {
			case constant.Value:
				rval = reflect.ValueOf(&out).Elem()
			case float64: // for infinities
				rval = reflect.ValueOf(&out).Elem()
			default:
				panic(fmt.Sprintf("unsupported node value %T for number node", out))
			}
		case *syntax.Map:
			var out map[interface{}]interface{}
			rval = reflect.ValueOf(&out).Elem()
			recurse = true
		case *syntax.List:
			var out []interface{}
			rval = reflect.ValueOf(&out).Elem()
			recurse = true
		case *syntax.Alias:
			return toValue(n.Target, path)
		default:
			return rval, fmt.Errorf("unsupported node type %T", node)
		}

		if recurse {
			_, err := unmarshal(rval, node, convention, path, merge, ctx, unmarshaler)
			if err != nil {
				return rval, err
			}
		}
		return rval, nil
	}

	if unmarshaler != nil {
		if ok, err := unmarshaler.UnmarshalValue(val, node); err != nil || ok {
			return val, newErr(err)
		}
	}

	if scalar, err := SetScalar(val, node); scalar {
		return val, err
	}

	switch kind := val.Kind(); kind {

	case reflect.Pointer:
		if _, ok := node.(*syntax.Nil); ok {
			// We have an explicit nil, therefore we must set the pointer to nil.
			val.Set(reflect.Zero(typ))
		} else {
			if val.IsNil() {
				val.Set(reflect.New(typ.Elem()))
			}
			if _, err := unmarshal(val.Elem(), node, convention, path, merge, ctx, unmarshaler); err != nil {
				return val, err
			}
		}

	case reflect.Array, reflect.Slice:
		if _, ok := node.(*syntax.Nil); ok {
			val.Set(reflect.Zero(typ))
			return val, nil
		}
		list, ok := node.(*syntax.List)
		if !ok {
			return val, newNodeErr("list")
		}
		if kind == reflect.Slice {
			l := len(list.Items)
			if val.Len() != l {
				val.Set(reflect.MakeSlice(typ, l, l))
			}
		}
		for idx, item := range list.Items {
			if idx >= val.Len() && kind == reflect.Array {
				return val, newErr(fmt.Errorf("cannot assign value to index %d: index out of bounds", idx))
			}
			if _, err := unmarshal(val.Index(idx), item, convention, append(path, fmt.Sprintf("[%d]", idx)), merge, ctx, unmarshaler); err != nil {
				return val, err
			}
		}

	case reflect.Map:
		if _, ok := node.(*syntax.Nil); ok {
			val.Set(reflect.Zero(typ))
			return val, nil
		}
		mapNode, ok := node.(*syntax.Map)
		if !ok {
			return val, newNodeErr("map")
		}
		if val.IsNil() || !merge {
			val.Set(reflect.MakeMap(typ))
		}
		for _, entry := range mapNode.Entries {
			switch key := entry.Key.(type) {
			case syntax.KeyPather:
				at := key.KeyPathComponents()
				p := path
				for _, e := range at {
					p = append(p, fmt.Sprintf("[%v]", e))
				}
				if err := set(val, entry.Value, convention, ctx, nil, unmarshaler, at...); err != nil {
					return val, err
				}
			default:
				rkey, err := unmarshal(reflect.New(typ.Key()).Elem(), entry.Key, convention, path, merge, ctx, unmarshaler)
				if err != nil {
					return val, err
				}

				if !isHashable(rkey) {
					// YAML allows complex (unhashable) map keys; skip them in Go maps.
					continue
				}

				rval := reflect.New(typ.Elem()).Elem()
				mval := val.MapIndex(rkey)
				if mval.IsValid() {
					rval.Set(mval)
				}
				set := !mval.IsValid()

				rval, err = unmarshal(rval, entry.Value, convention, append(path, fmt.Sprintf("[%v]", rkey.Interface())), merge, ctx, unmarshaler)
				if err != nil {
					return val, err
				}

				if set {
					val.SetMapIndex(rkey, rval)
				}
			}
		}

	case reflect.Struct:
		mapNode, ok := node.(*syntax.Map)
		if !ok {
			return val, newNodeErr("map")
		}
		if !merge {
			val.Set(reflect.Zero(typ))
		}

		for _, entry := range mapNode.Entries {
			entryKey := resolveAlias(entry.Key)
			switch key := entryKey.(type) {
			case syntax.KeyPather:
				at := key.KeyPathComponents()
				for _, e := range at {
					path = append(path, fmt.Sprintf("[%v]", e))
				}
				if err := set(val, entry.Value, convention, ctx, nil, unmarshaler, at...); err != nil {
					return val, err
				}
			case *syntax.String:
				field, ok := LookupField(val, convention, unmarshaler, key.Value)
				if !ok {
					continue
				}
				_, err := unmarshal(field.Value, entry.Value, field.Options.Naming, append(path, fmt.Sprintf(".%v", field.Name)), merge, ctx, unmarshaler)
				if err != nil {
					return val, err
				}
			case *syntax.Bool:
				var fieldname string
				if key.Value {
					fieldname = "true"
				} else {
					fieldname = "false"
				}
				field, ok := LookupField(val, convention, unmarshaler, fieldname)
				if !ok {
					continue
				}
				_, err := unmarshal(field.Value, entry.Value, field.Options.Naming, append(path, fmt.Sprintf(".%v", field.Name)), merge, ctx, unmarshaler)
				if err != nil {
					return val, err
				}
			case *syntax.Nil:
				field, ok := LookupField(val, convention, unmarshaler, "null")
				if !ok {
					continue
				}
				_, err := unmarshal(field.Value, entry.Value, field.Options.Naming, append(path, fmt.Sprintf(".%v", field.Name)), merge, ctx, unmarshaler)
				if err != nil {
					return val, err
				}
			default:
				return val, fmt.Errorf("unsupported key type %T", entryKey)
			}
		}

	case reflect.Interface:
		if merge && !val.IsNil() {
			if _, err := unmarshal(val.Elem(), node, convention, path, merge, ctx, unmarshaler); err != nil {
				return val, err
			}
		} else {
			rval, err := toValue(node, path)
			if err != nil {
				return val, err
			}
			val.Set(rval)
		}

	default:
		return val, fmt.Errorf("cannot assign %T to %v: unsupported type", node, typ)
	}

	return val, nil
}

type pathError struct {
	Full []interface{}
	Path []interface{}
	Err  error
}

func (e *pathError) Error() string {
	var out strings.Builder
	out.WriteString("<value>")
	for _, p := range e.Path {
		switch e := p.(type) {
		case int:
			fmt.Fprintf(&out, "[%d]", e)
		default:
			fmt.Fprintf(&out, ".%v", e)
		}
	}
	fmt.Fprintf(&out, ": %v", e.Err)
	return out.String()
}

func (e *pathError) Unwrap() error {
	return e.Err
}

func Set(val reflect.Value, node syntax.Value, convention encoding.NamingConvention, unmarshaler Unmarshaler, at ...interface{}) (outerr error) {
	ctx := unmarshalContext{sliceOffsets: make(map[string]int)}
	return set(val, node, convention, &ctx, nil, unmarshaler, at...)
}

func set(val reflect.Value, node syntax.Value, convention encoding.NamingConvention, ctx *unmarshalContext, path []interface{}, unmarshaler Unmarshaler, at ...interface{}) (outerr error) {
	if !val.IsValid() {
		panic("cannot call Set with invalid value")
	}

	wrapErr := func(err error) error {
		if err == nil {
			return nil
		}
		if pe, ok := err.(*pathError); ok {
			pe.Path = at[:len(at)-len(pe.Full)+1]
			pe.Full = at
		} else {
			err = &pathError{Full: at, Err: err}
		}
		return err
	}

	switch kind := val.Kind(); kind {
	case reflect.Pointer:
		if val.IsNil() {
			val.Set(reflect.New(val.Type().Elem()))
		}
		return set(val.Elem(), node, convention, ctx, path, unmarshaler, at...)
	}

	if len(at) == 0 {
		newval, err := unmarshal(val, node, convention, nil, true, ctx, unmarshaler)
		if err == nil {
			val.Set(newval)
		}
		return err
	}

	elem := at[0]
	rval := val
	for rval.Kind() == reflect.Interface {
		rval = rval.Elem()
		if !rval.IsValid() {
			if _, ok := elem.(int); ok {
				var out []interface{}
				rval = reflect.ValueOf(&out).Elem()
			} else {
				var out map[interface{}]interface{}
				rval = reflect.ValueOf(&out).Elem()
			}
		}
	}
	typ := rval.Type()

	velem := reflect.ValueOf(elem)
	switch kind := rval.Kind(); kind {
	case reflect.Pointer:
		if rval.IsNil() {
			rval.Set(reflect.New(typ.Elem()))
			val.Set(rval)
		}
		return set(rval.Elem(), node, convention, ctx, path, unmarshaler, at...)
	case reflect.Map:
		if !velem.Type().AssignableTo(typ.Key()) {
			return wrapErr(fmt.Errorf("cannot index %v with %T %q", typ, elem, elem))
		}
		if rval.IsNil() {
			rval.Set(reflect.MakeMap(typ))
			val.Set(rval)
		}
		newvval := reflect.New(typ.Elem()).Elem()
		vval := rval.MapIndex(velem)
		if vval.IsValid() {
			newvval.Set(vval)
		}
		err := set(newvval, node, convention, ctx, append(path, elem), unmarshaler, at[1:]...)
		if err != nil {
			return wrapErr(err)
		}
		rval.SetMapIndex(velem, newvval)
		return nil
	case reflect.Slice, reflect.Array:
		idx, ok := elem.(int)
		if !ok {
			return wrapErr(fmt.Errorf("cannot index slice or array with %T %q", elem, elem))
		}
		if kind == reflect.Slice && ctx.merge {
			var key strings.Builder
			for _, component := range path {
				value := fmt.Sprint(component)
				fmt.Fprintf(&key, "%T:%d:%s;", component, len(value), value)
			}
			base, ok := ctx.sliceOffsets[key.String()]
			if !ok {
				base = rval.Len()
				ctx.sliceOffsets[key.String()] = base
			}
			idx += base
		}
		if rval.Len() <= idx {
			if kind == reflect.Array {
				return wrapErr(fmt.Errorf("cannot index array at %d: index out of bounds", idx))
			}
			ncap := rval.Cap()
			for idx >= ncap {
				ncap = ncap*2 + 1
			}
			nval := reflect.MakeSlice(typ, idx+1, ncap)
			for i := 0; i < rval.Len(); i++ {
				nval.Index(i).Set(rval.Index(i))
			}
			if err := set(nval.Index(idx), node, convention, ctx, append(path, idx), unmarshaler, at[1:]...); err != nil {
				return wrapErr(err)
			}
			val.Set(nval)
			return nil
		}
		if err := set(rval.Index(idx), node, convention, ctx, append(path, idx), unmarshaler, at[1:]...); err != nil {
			return wrapErr(err)
		}
		return nil
	case reflect.Struct:
		fname, ok := elem.(string)
		if !ok {
			return nil
		}

		if field, ok := LookupField(rval, convention, unmarshaler, fname); ok {
			return wrapErr(set(field.Value, node, field.Options.Naming, ctx, append(path, elem), unmarshaler, at[1:]...))
		}
		return nil
	default:
		return wrapErr(fmt.Errorf("cannot index %v with %T key %q", typ, elem, elem))
	}
}

func SetScalar(to reflect.Value, node syntax.Value) (bool, error) {
	const (
		nodetypeString = "string"
		nodetypeNumber = "number"
		nodetypeBool   = "bool"
		nodetypeNil    = "nil"
	)

	if !to.IsValid() {
		return false, fmt.Errorf("invalid value is not a scalar")
	}

	var (
		value    interface{}
		nodetype string
	)
	switch n := node.(type) {
	case *syntax.String:
		value = n.Value
		nodetype = nodetypeString
	case *syntax.Number:
		value = n.Value
		nodetype = nodetypeNumber
	case *syntax.Bool:
		value = n.Value
		nodetype = nodetypeBool
	case *syntax.Nil:
		value = nil
		nodetype = nodetypeNil
	default:
		return false, nil
	}

	newNodeErr := func(exp string) error {
		return fmt.Errorf("config has %v, but expected %v instead", nodetype, exp)
	}

	if to.CanAddr() {
		switch ptr := to.Addr().Interface().(type) {
		case *big.Float:
			if nodetype != nodetypeNumber {
				return true, newNodeErr(nodetypeNumber)
			}
			switch constv := value.(type) {
			case constant.Value:
				switch v := constant.Val(constv).(type) {
				case int64:
					ptr.SetInt64(v)
				case *big.Int:
					ptr.SetInt(v)
				case *big.Float:
					ptr.Set(v)
				case *big.Rat:
					ptr.SetRat(v)
				default:
					panic(fmt.Sprintf("constant.Val returned an unexpected type %T", v))
				}
			case float64: // infinity and NaN
				ptr.Set(big.NewFloat(constv))
			default:
				panic(fmt.Sprintf("unsupported node value %T for number node", constv))
			}
			return true, nil
		case *big.Rat:
			if nodetype != nodetypeNumber {
				return true, newNodeErr(nodetypeNumber)
			}
			switch constv := value.(type) {
			case constant.Value:
				switch v := constant.Val(value.(constant.Value)).(type) {
				case int64:
					ptr.SetInt64(v)
				case *big.Int:
					ptr.SetInt(v)
				case *big.Float:
					v.Rat(ptr)
				case *big.Rat:
					ptr.Set(v)
				}
			case float64: // infinity and NaN
				return true, fmt.Errorf("cannot represent %f in *big.Rat", constv)
			default:
				panic(fmt.Sprintf("unsupported node value %T for number node", constv))
			}
			return true, nil
		case *big.Int:
			if nodetype != nodetypeNumber {
				return true, newNodeErr(nodetypeNumber)
			}
			switch constv := value.(type) {
			case constant.Value:
				switch v := constant.Val(value.(constant.Value)).(type) {
				case int64:
					ptr.SetInt64(v)
				case *big.Int:
					ptr.Set(v)
				case *big.Float:
					v.Int(ptr)
				case *big.Rat:
					ptr.Quo(v.Num(), v.Denom())
				}
			case float64: // infinity and NaN
				return true, fmt.Errorf("cannot represent %f in *big.Int", constv)
			default:
				panic(fmt.Sprintf("unsupported node value %T for number node", constv))
			}
			return true, nil
		case stdenc.TextUnmarshaler:
			if nodetype != nodetypeString {
				return true, newNodeErr(nodetypeString)
			}
			if err := ptr.UnmarshalText([]byte(value.(string))); err != nil {
				return true, err
			}
			return true, nil
		case *[]byte:
			if nodetype != nodetypeString {
				return true, newNodeErr(nodetypeString)
			}
			to.Set(reflect.ValueOf([]byte(value.(string))))
			return true, nil
		case *url.URL:
			if nodetype != nodetypeString {
				return true, newNodeErr(nodetypeString)
			}
			if err := ptr.UnmarshalBinary([]byte(value.(string))); err != nil {
				return true, err
			}
			return true, nil
		case *regexp.Regexp:
			if nodetype != nodetypeString {
				return true, newNodeErr(nodetypeString)
			}
			re, err := regexp.Compile(value.(string))
			if err != nil {
				return true, err
			}
			*ptr = *re
			return true, nil
		}
	}

	// Untyped interface{} gets filled in with an appropriate scalar value.
	if to.Type() == reflect.TypeOf((*interface{})(nil)).Elem() {
		if value != nil {
			to.Set(ToScalar(reflect.ValueOf(value)))
			return true, nil
		} else if nodetype == nodetypeNil {
			to.Set(reflect.Zero(to.Type()))
			return true, nil
		}
	}

	switch kind := to.Kind(); kind {

	case reflect.Bool:
		if nodetype != nodetypeBool {
			return true, newNodeErr(nodetypeBool)
		}
		to.SetBool(value.(bool))
		return true, nil

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if nodetype != nodetypeNumber {
			return true, newNodeErr(nodetypeNumber)
		}
		i, exact := constant.Int64Val(value.(constant.Value))
		if !exact {
			return true, fmt.Errorf("cannot assign %v to %v: value does not fit", value, to.Type())
		}
		to.SetInt(i)
		return true, nil

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if nodetype != nodetypeNumber {
			return true, newNodeErr(nodetypeNumber)
		}
		i, exact := constant.Uint64Val(value.(constant.Value))
		if !exact {
			return true, fmt.Errorf("cannot assign %v to %v: value does not fit", value, to.Type())
		}
		to.SetUint(i)
		return true, nil

	case reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		if nodetype != nodetypeNumber {
			return true, newNodeErr(nodetypeNumber)
		}
		switch constv := value.(type) {
		case constant.Value:
			f, _ := constant.Float64Val(constv)
			if kind == reflect.Complex64 || kind == reflect.Complex128 {
				to.SetComplex(complex(f, 0))
			} else {
				to.SetFloat(f)
			}
		case float64:
			if kind == reflect.Complex64 || kind == reflect.Complex128 {
				to.SetComplex(complex(constv, 0))
			} else {
				to.SetFloat(constv)
			}
		default:
			panic(fmt.Sprintf("unsupported node value %T for number node", constv))
		}
		return true, nil

	case reflect.String:
		if nodetype != nodetypeString {
			return true, newNodeErr(nodetypeString)
		}
		to.SetString(value.(string))
		return true, nil

	}

	return false, fmt.Errorf("%v is not a scalar", to.Type())
}

func ToScalar(val reflect.Value) reflect.Value {
	switch out := val.Interface().(type) {
	case bool:
		return reflect.ValueOf(&out).Elem()
	case string:
		return reflect.ValueOf(&out).Elem()
	case constant.Value:
		switch out.Kind() {
		case constant.Int:
			return ConstantToInt(out)
		case constant.Float:
			return ConstantToFloat(out)
		default:
			panic(fmt.Sprintf("unsupported constant kind %v for number node", out.Kind()))
		}
	case float64: // for infinites
		return reflect.ValueOf(&out).Elem()
	}
	return val
}

// ConstantToInt returns an int-like value from a constant. It will return an
// int, uint, or *big.Int depending on whether the value fits in the types
// in that order.
func ConstantToInt(constv constant.Value) reflect.Value {
	i, exact := constant.Int64Val(constv)
	if exact {
		return reflect.ValueOf(&i).Elem()
	}
	if constant.Sign(constv) > 0 {
		u, exact := constant.Uint64Val(constv)
		if exact {
			return reflect.ValueOf(&u).Elem()
		}
	}
	out := constant.Val(constv)
	return reflect.ValueOf(&out).Elem().Elem()
}

// ConstantToFloat returns a float-like value from a constant. It will return a
// float64, *big.Rat, or *big.Float depending on whether the value fits in the
// types in that order without losing precision.
func ConstantToFloat(constv constant.Value) reflect.Value {
	f, exact := constant.Float64Val(constv)
	if exact {
		return reflect.ValueOf(&f).Elem()
	}
	out := constant.Val(constv)
	return reflect.ValueOf(&out).Elem().Elem()
}

// MapPreprocessor is an optional interface that Unmarshaler implementations
// may satisfy to transform a *syntax.Map before its entries are unmarshaled.
// This hook allows format-specific map rewriting (e.g. YAML merge key
// expansion) without coupling the generic unmarshal logic to any one format.
type MapPreprocessor interface {
	PreprocessMap(*syntax.Map) (*syntax.Map, error)
}

func IsList(typ reflect.Type) bool {
	return typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array
}

func IsMap(typ reflect.Type) bool {
	return typ.Kind() == reflect.Map || typ.Kind() == reflect.Struct
}
