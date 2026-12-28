package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
)

// AXQLSchema describes the caller's effective permissions, not just the parser's catalog.
type AXQLSchema struct {
	axql.CatalogSchema
	Limits     axql.Limits `json:"limits"`
	Support    AXQLSupport `json:"support"`
	ReadOnly   bool        `json:"read_only"`
	AllowWrite bool        `json:"allow_write"`
}

// AXQLSchemaInfoFor returns a caller-tailored AXQL schema filtered strictly by
// cfg.AXQL bounds and caps.
func AXQLSchemaInfoFor(cfg config.Config, caps Capabilities) AXQLSchema {
	catalog := axql.Schema() // defensive copy, safe to restrict per caller
	sup := AXQLSupportInfoFor(cfg, caps)
	canBatch := caps.Has(ScopeBatchWrite)
	canMeta := canBatch && caps.Has(ScopeMetadataWrite)
	canPlace := canBatch && caps.Has(ScopeSessionLifecycle)
	canTranscript := caps.Has(ScopeTranscriptRead)
	canUpdateSessions := canMeta || canPlace

	filteredEntities := catalog.Entities[:0]
	for i := range catalog.Entities {
		e := catalog.Entities[i]
		if !canTranscript && axql.IsTranscriptEntity(e.Name) {
			continue
		}
		if e.Name == axql.EntitySessions {
			e.ReadOnly = !canUpdateSessions
			for j := range e.Fields {
				f := &e.Fields[j]
				if f.Name == axql.SessionFieldLocation {
					if !canPlace {
						f.Updatable, f.AllowedSet = false, nil
					}
					continue
				}
				if !canMeta {
					f.Updatable, f.AllowedSet = false, nil
					if f.Name == axql.SessionFieldStatus {
						f.Description = "Effective session status."
					}
				}
			}
		} else {
			e.ReadOnly = e.Name != axql.EntityLocations || !canBatch || !caps.Has(ScopeLocationWrite)
			for j := range e.Fields {
				f := &e.Fields[j]
				f.Updatable, f.AllowedSet = false, nil
			}
		}
		filteredEntities = append(filteredEntities, e)
	}
	catalog.Entities = filteredEntities
	return AXQLSchema{
		CatalogSchema: catalog,
		Limits:        AXQLParseLimitsFor(cfg),
		Support:       sup,
		ReadOnly:      sup.ReadOnly,
		AllowWrite:    sup.AllowWrite,
	}
}

func AXQLSchemaInfo(allowWrite bool) AXQLSchema {
	if allowWrite {
		return AXQLSchemaInfoFor(config.Config{}, AllCapabilities())
	}
	return AXQLSchemaInfoFor(config.Config{}, ReadOnlyCapabilities())
}

// AXQLSelectFields is the public SELECT allowlist. Only HTTP adds confirm;
// the service's peer, owner history and authenticated client scope are never inputs.
func AXQLSelectFields(req *AXQLRequest) map[string]any {
	return map[string]any{
		"query": &req.Query, "host": &req.Host, "local_only": &req.LocalOnly,
		"page_size": &req.PageSize, "cursor": &req.Cursor,
	}
}

// DecodeAXQLFields consumes each allowed field once, leaving omitted fields
// in the map. Query is required when declared. A nil map accepts only {}.
// Struct decoding would accept nulls, case variants and duplicate scope keys.
func DecodeAXQLFields(raw []byte, fields map[string]any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') || !utf8.Valid(raw) {
		return errors.New("expected a JSON object of AXQL arguments")
	}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[name] == nil {
			return fmt.Errorf("unknown or duplicate AXQL argument %q", name)
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, fields[name]) != nil {
			return fmt.Errorf("invalid AXQL argument %q", name)
		}
		delete(fields, name)
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') || len(bytes.Trim(raw[dec.InputOffset():], " \t\r\n")) != 0 {
		return errors.New("expected one AXQL argument object")
	}
	if fields["query"] != nil {
		return errors.New("query is required")
	}
	return nil
}

const MaxAXQLTokenBytes = 4096

// ValidAXQLToken checks wire bounds only. The service validates the token's
// purpose, signature, expiry and scope. Transports decide if empty is allowed.
func ValidAXQLToken(token string) bool {
	return len(token) <= MaxAXQLTokenBytes && utf8.ValidString(token) &&
		strings.TrimSpace(token) == token && strings.IndexFunc(token, unicode.IsControl) < 0
}
