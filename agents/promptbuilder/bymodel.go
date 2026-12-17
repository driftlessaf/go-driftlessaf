/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package promptbuilder

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"chainguard.dev/driftlessaf/agents/model"
)

// level is a selector's kind. Precedence between kinds comes from the order
// in which Resolve tries its candidates, not from these values.
type level int

const (
	levelDefault level = iota
	levelBackend
	levelProfile
	levelExact
)

// Selector names the models an overlay applies to: one canonical model id,
// every model in a prompt profile, or every model on a backend.
//
// The zero Selector stands for a slot's default and is never valid on an
// overlay.
type Selector struct {
	lvl   level
	value string
}

// ModelID selects the one model whose canonical id is id, in every provider
// spelling. NewByModel rejects an id that is not canonical, as
// [model.CanonicalID] defines it.
func ModelID(id string) Selector { return Selector{lvl: levelExact, value: id} }

// Profile selects every model in prompt profile p.
func Profile(p model.PromptProfile) Selector { return Selector{lvl: levelProfile, value: string(p)} }

// Backend selects every model on backend b.
func Backend(b model.Backend) Selector { return Selector{lvl: levelBackend, value: string(b)} }

// String returns "id:<id>", "profile:<profile>", "backend:<backend>", or
// "default" for the zero Selector.
func (s Selector) String() string {
	switch s.lvl {
	case levelExact:
		return "id:" + s.value
	case levelProfile:
		return "profile:" + s.value
	case levelBackend:
		return "backend:" + s.value
	default:
		return "default"
	}
}

// Slot declares a placeholder in a base prompt that overlays may replace.
type Slot struct {
	name string
	def  string
}

// NewSlot declares the placeholder name as a slot whose text is def, which may
// be empty, on every model no overlay selects.
func NewSlot(name string, def stringLiteral) Slot { return Slot{name: name, def: string(def)} }

// Overlay is the text of one slot for the models one selector names.
//
// Overlay text is program text: it comes only from a literal or an embedded
// file, and renders verbatim.
type Overlay struct {
	slot string
	sel  Selector
	text string
}

// NewOverlay returns text as the overlay for slot on the models sel names.
func NewOverlay(slot string, sel Selector, text stringLiteral) Overlay {
	return Overlay{slot: slot, sel: sel, text: string(text)}
}

// NewOverlayFromEmbed returns the file name in fsys as the overlay for slot on
// the models sel names. As with NewPromptFromEmbed, the embed.FS parameter
// limits the text to files compiled into the program.
func NewOverlayFromEmbed(slot string, sel Selector, fsys embed.FS, name string) (Overlay, error) {
	data, err := fsys.ReadFile(name)
	if err != nil {
		return Overlay{}, fmt.Errorf("reading the embedded overlay %q: %w", name, err)
	}
	return Overlay{slot: slot, sel: sel, text: string(data)}, nil
}

// MustNewOverlayFromEmbed is NewOverlayFromEmbed, and panics on error.
func MustNewOverlayFromEmbed(slot string, sel Selector, fsys embed.FS, name string) Overlay {
	o, err := NewOverlayFromEmbed(slot, sel, fsys, name)
	if err != nil {
		panic(err)
	}
	return o
}

// OverlayKey identifies one overlay of a ByModel by its slot and selector.
type OverlayKey struct {
	Slot     string
	Selector Selector
}

// Variant records which selector won each slot of a resolved prompt, as
// "slot=selector" pairs sorted by slot and joined by ";", for example
// "notes=profile:claude-5-5;tone=default". A plain *Prompt resolves with
// the empty Variant.
type Variant string

// Resolver returns the prompt to use for a logical model id, and the Variant
// that produced it.
type Resolver interface {
	Resolve(logicalModel string) (*Prompt, Variant, error)
}

var (
	_ Resolver = (*Prompt)(nil)
	_ Resolver = (*ByModel)(nil)
)

// Resolve returns p and the empty Variant for every model, so a *Prompt can
// stand wherever a Resolver is accepted with its bytes unchanged.
func (p *Prompt) Resolve(string) (*Prompt, Variant, error) {
	return p, "", nil
}

// ByModel is a base prompt whose slots resolve per logical model. It is
// immutable, and safe to share across goroutines.
type ByModel struct {
	base     *Prompt
	defaults map[string]string
	overlays map[string]map[Selector]string
}

// NewByModel returns base with slots that overlays fill per model.
//
// Each slot must name a placeholder of base that is not already bound, and is
// declared once. Every overlay must name a declared slot and a non-empty
// selector, and a ModelID selector must hold a canonical id. No two overlays
// share a slot and selector. Slot defaults and overlay texts may not contain
// placeholders. Text outside the slots is fixed: no overlay can change it.
func NewByModel(base *Prompt, slots []Slot, overlays ...Overlay) (*ByModel, error) {
	if base == nil {
		return nil, errors.New("NewByModel: base is nil")
	}
	if len(slots) == 0 {
		return nil, errors.New("NewByModel: no slots declared; a prompt with no slots is a plain *Prompt")
	}
	b := &ByModel{
		base:     base,
		defaults: make(map[string]string, len(slots)),
		overlays: make(map[string]map[Selector]string, len(slots)),
	}
	for _, s := range slots {
		if _, dup := b.defaults[s.name]; dup {
			return nil, fmt.Errorf("NewByModel: slot %q declared twice", s.name)
		}
		if err := existsAndUnbound(base.bindings, s.name); err != nil {
			return nil, fmt.Errorf("NewByModel: slot %q: %w", s.name, err)
		}
		if err := noPlaceholders(s.def); err != nil {
			return nil, fmt.Errorf("NewByModel: slot %q default: %w", s.name, err)
		}
		b.defaults[s.name] = s.def
		b.overlays[s.name] = map[Selector]string{}
	}
	for _, o := range overlays {
		bySel, ok := b.overlays[o.slot]
		if !ok {
			return nil, fmt.Errorf("NewByModel: overlay at %s names undeclared slot %q", o.sel, o.slot)
		}
		if o.sel.lvl == levelDefault || o.sel.value == "" {
			return nil, fmt.Errorf("NewByModel: overlay for slot %q has the empty selector %q", o.slot, o.sel)
		}
		if canon := model.CanonicalID(o.sel.value); o.sel.lvl == levelExact && canon != o.sel.value {
			return nil, fmt.Errorf("NewByModel: overlay for slot %q at %s: %q is not a canonical model id; use %q", o.slot, o.sel, o.sel.value, canon)
		}
		if _, dup := bySel[o.sel]; dup {
			return nil, fmt.Errorf("NewByModel: two overlays for slot %q at %s", o.slot, o.sel)
		}
		if err := noPlaceholders(o.text); err != nil {
			return nil, fmt.Errorf("NewByModel: overlay for slot %q at %s: %w", o.slot, o.sel, err)
		}
		bySel[o.sel] = o.text
	}
	return b, nil
}

// MustNewByModel is NewByModel, and panics on error.
func MustNewByModel(base *Prompt, slots []Slot, overlays ...Overlay) *ByModel {
	b, err := NewByModel(base, slots, overlays...)
	if err != nil {
		panic(err)
	}
	return b
}

// noPlaceholders rejects text that parses to any placeholder. Slot text is
// bound verbatim, so a placeholder in it would reach the model as literal
// braces instead of being bound.
func noPlaceholders(text string) error {
	p, err := newPrompt(text)
	if err != nil {
		return err
	}
	if len(p.bindings) > 0 {
		return fmt.Errorf("text contains placeholders %q", slices.Sorted(maps.Keys(p.bindings)))
	}
	return nil
}

// Resolve binds each slot to its overlay for logicalModel, or to its default.
//
// The candidates, most specific first, are the model's canonical id, its
// prompt profile, and its backend, as [model.Resolve] reports them. An id in
// no profile table still gets its backend's overlay when model recognizes its
// shape, as a new Claude or GPT id does. An id that matches no routing shape
// in model has no profile or backend, so it gets every slot's default, unless
// an overlay names that exact id: NewByModel accepts any canonical id as a
// ModelID.
func (b *ByModel) Resolve(logicalModel string) (*Prompt, Variant, error) {
	info := model.Resolve(logicalModel)
	return b.resolve(logicalModel, []Selector{
		ModelID(model.CanonicalID(logicalModel)),
		Profile(info.PromptProfile),
		Backend(info.Backend),
	})
}

// resolve binds each slot to its overlay at the first of candidates that has
// one, or to its default. With no candidates, every slot takes its default.
// logicalModel only labels errors.
func (b *ByModel) resolve(logicalModel string, candidates []Selector) (*Prompt, Variant, error) {
	// ByModel is exported, so a caller can declare one without NewByModel.
	// Fail here rather than return a nil prompt that panics at Build.
	if b == nil || b.base == nil {
		return nil, "", errors.New("promptbuilder: ByModel was not built with NewByModel")
	}
	p := b.base
	names := slices.Sorted(maps.Keys(b.defaults))
	parts := make([]string, 0, len(names))
	for _, name := range names {
		text, won := b.defaults[name], Selector{}
		for _, c := range candidates {
			// An empty candidate, such as PromptProfileNone, never matches:
			// NewByModel rejects empty selectors on overlays.
			if t, ok := b.overlays[name][c]; ok {
				text, won = t, c
				break
			}
		}
		var err error
		if p, err = p.bind(name, &literalBinding{val: text}); err != nil {
			return nil, "", fmt.Errorf("resolving slot %q for %q: %w", name, logicalModel, err)
		}
		parts = append(parts, name+"="+won.String())
	}
	return p, Variant(strings.Join(parts, ";")), nil
}

// DefaultSlots returns a Resolver that resolves r with every slot at its
// default, whatever logical model it is given. It is for measuring an overlay
// against the base on the same model: one run resolves r, the other
// DefaultSlots(r).
//
// For a *ByModel, the result gives the prompt and Variant that the ByModel
// gives a model no overlay matches: every slot holds its default and is
// recorded as "slot=default". A *Prompt has no slots, so DefaultSlots returns
// it unchanged. For any other Resolver, including nil, the result's Resolve
// returns an error: DefaultSlots cannot see that resolver's defaults, and must
// not let it resolve overlays in a run that claims to use the base.
//
// A Resolver that DefaultSlots returned is returned unchanged, so wrapping
// twice resolves, or fails with the same error, as wrapping once.
func DefaultSlots(r Resolver) Resolver {
	switch r := r.(type) {
	case *Prompt:
		return r
	case *ByModel:
		return defaultSlots{b: r}
	case defaultSlots:
		return r
	case unresolvable:
		return r
	case nil:
		return unresolvable{err: errors.New("promptbuilder: DefaultSlots: the Resolver is nil")}
	default:
		return unresolvable{err: fmt.Errorf("promptbuilder: DefaultSlots: cannot see the slot defaults of a %T; only *ByModel and *Prompt are supported", r)}
	}
}

// defaultSlots resolves a ByModel with no candidates, so every slot takes its
// default.
type defaultSlots struct{ b *ByModel }

func (d defaultSlots) Resolve(logicalModel string) (*Prompt, Variant, error) {
	return d.b.resolve(logicalModel, nil)
}

// unresolvable is a Resolver that always returns err.
type unresolvable struct{ err error }

func (u unresolvable) Resolve(string) (*Prompt, Variant, error) { return nil, "", u.err }

// Overlays returns the slot and selector of every overlay, sorted by slot and
// then selector.
func (b *ByModel) Overlays() []OverlayKey {
	var keys []OverlayKey
	for slot, bySel := range b.overlays {
		for sel := range bySel {
			keys = append(keys, OverlayKey{Slot: slot, Selector: sel})
		}
	}
	slices.SortFunc(keys, func(a, b OverlayKey) int {
		return cmp.Or(cmp.Compare(a.Slot, b.Slot), cmp.Compare(a.Selector.String(), b.Selector.String()))
	})
	return keys
}
