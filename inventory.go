package mcpkit

import (
	"reflect"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// CatalogEntry is one committed tool of an endpoint.
type CatalogEntry struct {
	// Tool is a deep copy of the final frozen descriptor, the one tools/list
	// publishes on this endpoint.
	Tool *mcp.Tool
	// Package is zero for a direct tool.
	Package PackageInfo
	// Suggested and Effective are the module's wording and the wording after
	// the host's entry, before profile selection; zero for a direct tool.
	Suggested, Effective ToolWording
	// Based is the pin of Suggested; empty for a direct tool.
	Based string
	// RequiresApproval is true for a write declared with Prepare.
	RequiresApproval bool
	// Effect is the declared write effect. Ignore it for read-only tools.
	Effect WriteEffect
}

// record is a committed tool: its descriptor, shared with the SDK server
// and never changed after commit, its wording review and declared effect.
type record struct {
	desc   *mcp.Tool
	review review
	effect effect
}

// publish appends a committed batch to ep's catalog at once.
func (ep *Endpoint) publish(records []*record) {
	ep.catalog.Lock()
	defer ep.catalog.Unlock()
	ep.records = append(ep.records, records...)
}

// Catalog returns every tool committed on ep, direct and packaged, in
// registration order, as one coherent snapshot: a package's tools appear all
// together or not at all. It ignores any CatalogFilter, so it shows what an
// unfiltered tools/list publishes, not what a caller may see. It never seals,
// registers, filters, authorizes, calls a tool or serves, and it may be
// called from Admit or Registered. Each entry is a deep copy: changing it
// changes nothing else.
func (ep *Endpoint) Catalog() []CatalogEntry {
	ep.catalog.Lock()
	records := slices.Clone(ep.records)
	ep.catalog.Unlock()
	out := make([]CatalogEntry, 0, len(records))
	for _, r := range records {
		out = append(out, CatalogEntry{Tool: deepCopy(r.desc), Package: r.review.info,
			Suggested: r.review.suggested.clone(), Effective: r.review.effective.clone(), Based: r.review.based,
			RequiresApproval: r.effect.approval, Effect: r.effect.change})
	}
	return out
}

// deepCopy returns a copy of v that shares no mutable memory with it. Unlike
// snapshot it never encodes: a value held in an interface keeps its dynamic
// type (a *jsonschema.Schema stays one, a json.Number stays exact) and no
// marshaler runs. It is total: what it cannot copy deeply (a func, a channel,
// a struct's unexported fields) it copies as is; a frozen descriptor holds
// none of those. Shared and cyclic pointers stay shared and cyclic.
func deepCopy[T any](v T) T {
	d := deepCopier{seen: map[ptrKey]reflect.Value{}}
	out, _ := d.copy(reflect.ValueOf(&v).Elem()).Interface().(T)
	return out
}

type deepCopier struct{ seen map[ptrKey]reflect.Value }

func (d deepCopier) copy(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		key := ptrKey{p: v.Pointer(), t: v.Type()}
		if p, ok := d.seen[key]; ok {
			return p
		}
		p := reflect.New(v.Type().Elem())
		d.seen[key] = p
		p.Elem().Set(d.copy(v.Elem()))
		return p
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(d.copy(v.Elem()))
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			out.Index(i).Set(d.copy(v.Index(i)))
		}
		return out
	case reflect.Array:
		out := reflect.New(v.Type()).Elem()
		for i := range v.Len() {
			out.Index(i).Set(d.copy(v.Index(i)))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			out.SetMapIndex(it.Key(), d.copy(it.Value()))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				out.Field(i).Set(d.copy(v.Field(i)))
			}
		}
		return out
	}
	return v
}
