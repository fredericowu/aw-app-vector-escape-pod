package main

import (
	"fmt"
	"math"
	"strings"
)

// Args are the tool-call arguments with typed, validating accessors.
type Args map[string]any

func (a Args) Str(k string) string {
	if v, ok := a[k]; ok && v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

func (a Args) Has(k string) bool { v, ok := a[k]; return ok && v != nil }

func (a Args) Num(k string, def float64) (float64, error) {
	v, ok := a[k]
	if !ok || v == nil {
		return def, nil
	}
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s must be a number", k)
	}
	return f, nil
}

// Range returns a number that must lie in [lo, hi].
func (a Args) Range(k string, def, lo, hi float64) (float64, error) {
	f, err := a.Num(k, def)
	if err != nil {
		return 0, err
	}
	if f < lo || f > hi {
		return 0, fmt.Errorf("%s must be between %v and %v (got %v)", k, lo, hi, f)
	}
	return f, nil
}

func (a Args) Bool(k string) bool { b, _ := a[k].(bool); return b }

// Schema helpers.
func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any  { return map[string]any{"type": "number", "description": desc} }
func intg(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func enum(desc string, vals ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": vals}
}

const serialDesc = "Robot serial (ESN). Optional when exactly one robot is paired with this pod."

// schema builds an object schema. robot=true adds the optional serial property.
func schema(robot bool, required []string, props map[string]any) map[string]any {
	p := map[string]any{}
	for k, v := range props {
		p[k] = v
	}
	if robot {
		p["serial"] = str(serialDesc)
	}
	s := map[string]any{"type": "object", "properties": p}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}
