package config

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/affer-dev/affer/internal/schema"
)

// checkPath rejects prototype-pollution vector segments.
func checkPath(dotPath string) error {
	segs := strings.Split(dotPath, ".")
	for _, s := range segs {
		if schema.IsForbiddenKey(s) {
			return fmt.Errorf("forbidden key %q in path %q", s, dotPath)
		}
	}
	return nil
}

// Get resolves a dot path against cfg, returning the value and whether
// it exists. Map keys (providers.foo, mcpServers.bar) and numeric array
// indices (contextPaths.0) are supported, as are nested fields like
// permissions.defaultMode and model.provider.
func Get(cfg *Config, dotPath string) (any, bool) {
	if cfg == nil {
		return nil, false
	}
	if err := checkPath(dotPath); err != nil {
		return nil, false
	}
	segs := strings.Split(dotPath, ".")
	v := reflect.ValueOf(cfg).Elem()
	for _, seg := range segs {
		v = navigateStep(v, seg)
		if !v.IsValid() {
			return nil, false
		}
	}
	if !v.CanInterface() {
		return nil, false
	}
	return v.Interface(), true
}

func navigateStep(v reflect.Value, seg string) reflect.Value {
	if !v.IsValid() {
		return v
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(ModelRef{}) {
			switch seg {
			case "provider":
				return v.FieldByName("Provider")
			case "id":
				return v.FieldByName("ID")
			}
			return reflect.Value{}
		}
		f, ok := structFieldByJSONTag(v, seg)
		if !ok {
			return reflect.Value{}
		}
		return f
	case reflect.Map:
		if v.IsNil() {
			return reflect.Value{}
		}
		keyVal := reflect.ValueOf(seg)
		if !keyVal.Type().ConvertibleTo(v.Type().Key()) {
			return reflect.Value{}
		}
		return v.MapIndex(keyVal.Convert(v.Type().Key()))
	case reflect.Slice:
		idx, err := strconv.Atoi(seg)
		if err != nil || idx < 0 || idx >= v.Len() {
			return reflect.Value{}
		}
		return v.Index(idx)
	case reflect.Ptr:
		if v.IsNil() {
			return reflect.Value{}
		}
		return navigateStep(v.Elem(), seg)
	}
	return reflect.Value{}
}

func structFieldByJSONTag(v reflect.Value, name string) (reflect.Value, bool) {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		if comma := strings.Index(tag, ","); comma >= 0 {
			tag = tag[:comma]
		}
		if tag == "" {
			continue
		}
		if tag == name {
			return v.Field(i), true
		}
	}
	return reflect.Value{}, false
}
