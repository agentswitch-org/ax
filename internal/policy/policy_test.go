package policy

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestAllScopesCanonicalOrderAndCopy(t *testing.T) {
	want := []string{
		ScopeRead,
		ScopeTranscriptRead,
		ScopeMetadataWrite,
		ScopeSessionInteract,
		ScopeSessionLifecycle,
		ScopeLocationWrite,
		ScopeBatchWrite,
		ScopeRemoteWrite,
	}
	got := AllScopes()
	if !slices.Equal(got, want) {
		t.Fatalf("AllScopes() = %v, want %v", got, want)
	}
	got[0] = "mutated"
	if again := AllScopes(); !slices.Equal(again, want) {
		t.Fatalf("AllScopes() was mutated via returned slice: %v", again)
	}
}

func TestParseScopes(t *testing.T) {
	t.Run("empty input returns nil", func(t *testing.T) {
		got, err := ParseScopes(nil)
		if err != nil || got != nil {
			t.Fatalf("ParseScopes(nil) = (%v, %v), want (nil, nil)", got, err)
		}
		got, err = ParseScopes([]string{})
		if err != nil || got != nil {
			t.Fatalf("ParseScopes([]) = (%v, %v), want (nil, nil)", got, err)
		}
	})

	t.Run("trim lowercase deduplicate canonical order", func(t *testing.T) {
		got, err := ParseScopes([]string{" BATCH:WRITE ", "read", "Metadata:Write", "batch:write"})
		if err != nil {
			t.Fatalf("ParseScopes() error = %v", err)
		}
		want := []string{ScopeRead, ScopeMetadataWrite, ScopeBatchWrite}
		if !slices.Equal(got, want) {
			t.Fatalf("ParseScopes() = %v, want %v", got, want)
		}
	})

	t.Run("wildcard and all expand to all scopes", func(t *testing.T) {
		for _, raw := range [][]string{{"*"}, {" all "}, {"ALL", "read"}} {
			got, err := ParseScopes(raw)
			if err != nil {
				t.Fatalf("ParseScopes(%v) error = %v", raw, err)
			}
			if !slices.Equal(got, AllScopes()) {
				t.Fatalf("ParseScopes(%v) = %v, want %v", raw, got, AllScopes())
			}
		}
	})

	t.Run("rejects empty and unknown scopes with valid list", func(t *testing.T) {
		for _, bad := range [][]string{
			{""},
			{"   "},
			{"read", ""},
			{"unknown"},
			{"*", "typo:write"},
			{"write"},
		} {
			got, err := ParseScopes(bad)
			if err == nil {
				t.Fatalf("ParseScopes(%v) = %v, want error", bad, got)
			}
			for _, valid := range AllScopes() {
				if !strings.Contains(err.Error(), valid) {
					t.Errorf("error %q missing valid scope %q", err.Error(), valid)
				}
			}
		}
	})
}

func TestCapabilitiesBehaviorAndImmutability(t *testing.T) {
	var zero Capabilities
	if !zero.IsZero() || !zero.ReadOnly() || zero.AllowWrite() || zero.AllowAXQLWrite() || zero.Has(ScopeRead) || zero.Scopes() != nil {
		t.Fatalf("zero Capabilities unexpected state: %+v", zero)
	}

	ro := ReadOnly()
	if ro.IsZero() || !ro.ReadOnly() || ro.AllowWrite() || ro.AllowAXQLWrite() || !ro.Has(ScopeRead) || ro.Has(ScopeTranscriptRead) || ro.Has(ScopeMetadataWrite) {
		t.Fatalf("ReadOnly() unexpected state: %+v", ro)
	}
	if !slices.Equal(ro.Scopes(), []string{ScopeRead}) {
		t.Fatalf("ReadOnly().Scopes() = %v", ro.Scopes())
	}

	all := All()
	if all.IsZero() || all.ReadOnly() || !all.AllowWrite() || !all.AllowAXQLWrite() || !all.Has(ScopeTranscriptRead) {
		t.Fatalf("All() unexpected state: %+v", all)
	}
	for _, s := range AllScopes() {
		if !all.Has(s) {
			t.Errorf("All().Has(%q) = false", s)
		}
	}
	if all.Has("") || all.Has("unknown") || all.Has("READ") {
		t.Errorf("All().Has matched invalid scope")
	}

	// Mutating Scopes() slice must not affect Capabilities.
	sc := all.Scopes()
	sc[0] = "tampered"
	if !slices.Equal(all.Scopes(), AllScopes()) {
		t.Fatalf("Scopes() mutation affected Capabilities")
	}

	// FromScopes behavior.
	caps, err := FromScopes([]string{ScopeMetadataWrite, ScopeBatchWrite}, true)
	if err != nil || caps != ReadOnly() {
		t.Fatalf("FromScopes(..., readOnly=true) = (%+v, %v), want ReadOnly", caps, err)
	}

	caps, err = FromScopes(nil, false)
	if err != nil || caps != All() {
		t.Fatalf("FromScopes(nil, false) = (%+v, %v), want All", caps, err)
	}

	caps, err = FromScopes([]string{ScopeMetadataWrite}, false)
	if err != nil {
		t.Fatalf("FromScopes([metadata:write], false) err = %v", err)
	}
	if !caps.Has(ScopeRead) || !caps.Has(ScopeMetadataWrite) || !caps.AllowWrite() || caps.ReadOnly() || caps.AllowAXQLWrite() {
		t.Fatalf("metadata-only caps unexpected: %v", caps.Scopes())
	}

	// Non-write transcript:read scope must NOT imply write or AXQL write,
	// and read-only / read-only-scopes / write-only-scopes must NOT imply transcript:read.
	trCaps, err := FromScopes([]string{ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatalf("FromScopes([transcript:read], false) err = %v", err)
	}
	if !trCaps.Has(ScopeRead) || !trCaps.Has(ScopeTranscriptRead) || trCaps.AllowWrite() || !trCaps.ReadOnly() || trCaps.AllowAXQLWrite() {
		t.Fatalf("transcript:read caps unexpected: scopes=%v allowWrite=%v readOnly=%v axqlWrite=%v",
			trCaps.Scopes(), trCaps.AllowWrite(), trCaps.ReadOnly(), trCaps.AllowAXQLWrite())
	}
	if !slices.Equal(trCaps.Scopes(), []string{ScopeRead, ScopeTranscriptRead}) {
		t.Fatalf("transcript:read Scopes() = %v", trCaps.Scopes())
	}
	readOnlyFlagCaps, err := FromScopes([]string{ScopeTranscriptRead}, true)
	if err != nil || readOnlyFlagCaps != ReadOnly() || readOnlyFlagCaps.Has(ScopeTranscriptRead) {
		t.Fatalf("FromScopes([transcript:read], readOnly=true) = (%v, %v), want ReadOnly without transcript:read", readOnlyFlagCaps.Scopes(), err)
	}
	readScopeOnly, err := FromScopes([]string{ScopeRead}, false)
	if err != nil || readScopeOnly.Has(ScopeTranscriptRead) || readScopeOnly.AllowWrite() || !readScopeOnly.ReadOnly() {
		t.Fatalf("FromScopes([read], false) = (%v, %v), want read only without transcript:read", readScopeOnly.Scopes(), err)
	}
	if caps.Has(ScopeTranscriptRead) {
		t.Fatalf("metadata-only caps unexpectedly granted transcript:read: %v", caps.Scopes())
	}

	if _, err := FromScopes([]string{"bad:scope"}, false); err == nil {
		t.Fatal("FromScopes accepted invalid scope")
	}

	// AllowAXQLWrite matrix.
	for _, tc := range []struct {
		scopes []string
		want   bool
	}{
		{[]string{ScopeRead}, false},
		{[]string{ScopeTranscriptRead}, false},
		{[]string{ScopeRead, ScopeTranscriptRead}, false},
		{[]string{ScopeBatchWrite}, false},
		{[]string{ScopeBatchWrite, ScopeTranscriptRead}, false},
		{[]string{ScopeMetadataWrite}, false},
		{[]string{ScopeLocationWrite}, false},
		{[]string{ScopeSessionLifecycle}, false},
		{[]string{ScopeBatchWrite, ScopeSessionInteract}, false},
		{[]string{ScopeBatchWrite, ScopeRemoteWrite}, false},
		{[]string{ScopeBatchWrite, ScopeMetadataWrite}, true},
		{[]string{ScopeBatchWrite, ScopeLocationWrite}, true},
		{[]string{ScopeBatchWrite, ScopeSessionLifecycle}, true},
	} {
		c, err := FromScopes(tc.scopes, false)
		if err != nil {
			t.Fatalf("FromScopes(%v) err = %v", tc.scopes, err)
		}
		if got := c.AllowAXQLWrite(); got != tc.want {
			t.Errorf("FromScopes(%v).AllowAXQLWrite() = %v, want %v", tc.scopes, got, tc.want)
		}
	}

	// Intersect and Without preserve immutability.
	a, _ := FromScopes([]string{ScopeMetadataWrite, ScopeLocationWrite, ScopeBatchWrite}, false)
	b, _ := FromScopes([]string{ScopeLocationWrite, ScopeSessionLifecycle, ScopeBatchWrite}, false)
	inter := a.Intersect(b)
	if !slices.Equal(inter.Scopes(), []string{ScopeRead, ScopeLocationWrite, ScopeBatchWrite}) {
		t.Fatalf("Intersect = %v", inter.Scopes())
	}
	if !a.Has(ScopeMetadataWrite) || !b.Has(ScopeSessionLifecycle) {
		t.Fatalf("Intersect mutated operands")
	}
	if z := all.Intersect(zero); !z.IsZero() {
		t.Fatalf("All().Intersect(zero) = %v, want zero", z)
	}
	dropped := all.Without(ScopeLocationWrite)
	if dropped.Has(ScopeLocationWrite) || !all.Has(ScopeLocationWrite) || !dropped.Has(ScopeMetadataWrite) {
		t.Fatalf("Without(ScopeLocationWrite) = %v", dropped.Scopes())
	}
}

func TestCapabilitiesContextHelpers(t *testing.T) {
	if caps, ok := CapabilitiesFromContext(nil); ok || !caps.IsZero() {
		t.Fatalf("CapabilitiesFromContext(nil) = (%v, %v), want (zero, false)", caps, ok)
	}
	if caps, ok := CapabilitiesFromContext(context.Background()); ok || !caps.IsZero() {
		t.Fatalf("CapabilitiesFromContext(bg) = (%v, %v), want (zero, false)", caps, ok)
	}

	want, err := FromScopes([]string{ScopeMetadataWrite, ScopeBatchWrite}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithCapabilities(context.Background(), want)
	got, ok := CapabilitiesFromContext(ctx)
	if !ok || got != want {
		t.Fatalf("CapabilitiesFromContext() = (%v, %v), want (%v, true)", got, ok, want)
	}

	ctxFromNil := WithCapabilities(nil, ReadOnly())
	got, ok = CapabilitiesFromContext(ctxFromNil)
	if !ok || got != ReadOnly() {
		t.Fatalf("WithCapabilities(nil, ReadOnly()) = (%v, %v)", got, ok)
	}
}
