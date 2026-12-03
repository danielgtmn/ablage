package cosmosstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ownlabs-dev/ablage"
)

// Documents. All tables of a store share one container and one logical
// partition (the store's partition key value), so a transaction can be
// one transactional batch. A row is
//
//	{"id": "<table>|<escaped row id>", "pk": "<partition>", "t": "<table>",
//	 "r": "<row id>", "v": {"<field>": <encoded value>, ...}}
//
// A unique value is claimed by a guard document whose id is derived from
// the index and the values; creating it fails if the value is taken:
//
//	{"id": "~u|<table>|<hash>", "pk": ..., "t": "~u", "tb": "<table>",
//	 "ix": "<field>,<field>", "r": "<owner row id>"}
//
// The schema document "~schema" holds the migrated tables.
type doc struct {
	ID   string                     `json:"id"`
	PK   string                     `json:"pk"`
	T    string                     `json:"t"`
	R    string                     `json:"r,omitempty"`
	V    map[string]json.RawMessage `json:"v,omitempty"`
	TB   string                     `json:"tb,omitempty"`
	IX   string                     `json:"ix,omitempty"`
	ETag string                     `json:"_etag,omitempty"`
}

const (
	guardType  = "~u"
	schemaType = "~schema"
	schemaID   = "~schema"
)

// rowDocID is the document id of a row. Cosmos ids must not hold / \ ? #
// and are at most 255 characters; those are escaped, long ids hashed.
func rowDocID(table, id string) string {
	var b strings.Builder
	b.WriteString(table)
	b.WriteByte('|')
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c == '/' || c == '\\' || c == '?' || c == '#' || c == '%' || c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	if b.Len() > 200 {
		sum := sha256.Sum256([]byte(id))
		return table + "|~h" + hex.EncodeToString(sum[:])
	}
	return b.String()
}

// guardDocID is the document id claiming the values of a unique index.
func guardDocID(table string, fields []string, vals []json.RawMessage) string {
	h := sha256.New()
	for i, f := range fields {
		h.Write([]byte(f))
		h.Write([]byte{0})
		h.Write(vals[i])
		h.Write([]byte{0})
	}
	return guardType + "|" + table + "|" + hex.EncodeToString(h.Sum(nil))
}

// encode turns a canonical value into JSON that Cosmos DB compares and
// sorts as ablage.Compare does:
//
//   - String: the string. Cosmos compares strings by code point, which is
//     the byte order of UTF-8.
//   - Int, Float: 16 hex digits of the bits, mapped so that the order of
//     the strings is the order of the numbers. JSON numbers are doubles:
//     they lose int64 precision and cannot hold ±Inf.
//   - Bool: true or false.
//   - Time: fixed-width UTC text to the microsecond (years 1 to 9999).
//   - Bytes: lower-case hex, which keeps the byte order.
//   - JSON: the JSON text as a string, so the JSON null stays apart from
//     NULL and the value comes back unchanged.
//   - NULL: null, which sorts before every other value.
func encode(typ ablage.Type, v any) json.RawMessage {
	if v == nil {
		return json.RawMessage("null")
	}
	var x any
	switch typ {
	case ablage.String:
		x = v.(string)
	case ablage.Int:
		x = fmt.Sprintf("%016x", uint64(v.(int64))^(1<<63))
	case ablage.Float:
		f := v.(float64)
		if f == 0 {
			f = 0 // -0 equals 0
		}
		bits := math.Float64bits(f)
		if bits>>63 == 1 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		x = fmt.Sprintf("%016x", bits)
	case ablage.Bool:
		x = v.(bool)
	case ablage.Time:
		x = v.(time.Time).UTC().Format(timeLayout)
	case ablage.Bytes:
		x = hex.EncodeToString(v.([]byte))
	case ablage.JSON:
		x = string(v.(json.RawMessage))
	default:
		panic(fmt.Sprintf("cosmosstore: unknown type %v", typ))
	}
	b, err := json.Marshal(x)
	if err != nil {
		panic(err) // canonical values always marshal
	}
	return b
}

const timeLayout = "2006-01-02T15:04:05.000000Z"

// decode reverses encode.
func decode(typ ablage.Type, raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if typ == ablage.Bool {
		var b bool
		err := json.Unmarshal(raw, &b)
		return b, err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("cosmosstore: %s value %s: %w", typ, raw, err)
	}
	switch typ {
	case ablage.String:
		return s, nil
	case ablage.Int:
		u, err := strconv.ParseUint(s, 16, 64)
		return int64(u ^ (1 << 63)), err
	case ablage.Float:
		bits, err := strconv.ParseUint(s, 16, 64)
		if bits>>63 == 1 {
			bits &^= 1 << 63
		} else {
			bits = ^bits
		}
		return math.Float64frombits(bits), err
	case ablage.Time:
		return time.Parse(timeLayout, s)
	case ablage.Bytes:
		return hex.DecodeString(s)
	case ablage.JSON:
		return json.RawMessage(s), nil
	}
	return nil, fmt.Errorf("cosmosstore: unknown type %v", typ)
}

// rowDoc builds the document of a row.
func rowDoc(t ablage.Table, pk string, row ablage.Row) doc {
	d := doc{ID: rowDocID(t.Name, row["id"].(string)), PK: pk, T: t.Name, R: row["id"].(string), V: map[string]json.RawMessage{}}
	for _, f := range t.Fields {
		d.V[f.Name] = encode(f.Type, row[f.Name])
	}
	return d
}

// rowOf decodes a row document. Fields the document lacks (it predates
// them and was not backfilled) read as NULL or the zero value.
func rowOf(t ablage.Table, d doc) (ablage.Row, error) {
	row := ablage.Row{"id": d.R}
	for _, f := range t.Fields {
		v, err := decode(f.Type, d.V[f.Name])
		if err != nil {
			return nil, fmt.Errorf("cosmosstore: %s.%s of %q: %w", t.Name, f.Name, d.R, err)
		}
		if v == nil && !f.Nullable {
			v = f.Zero()
		}
		row[f.Name] = v
	}
	return row, nil
}

// guardID returns the guard document id for the unique index over fields
// for row, or "" if the row claims no value: a field is NULL, or the row
// is soft-deleted.
func guardID(t ablage.Table, fields []string, row ablage.Row) string {
	if t.SoftDelete != "" && row[t.SoftDelete] != nil {
		return ""
	}
	vals := make([]json.RawMessage, len(fields))
	for i, name := range fields {
		v := row[name]
		if v == nil {
			return ""
		}
		f, _ := t.Field(name)
		vals[i] = encode(f.Type, v)
	}
	return guardDocID(t.Name, fields, vals)
}

// uniqueIndexes returns the field lists of the unique indexes of t.
func uniqueIndexes(t ablage.Table) [][]string {
	var out [][]string
	for _, ix := range t.AllIndexes() {
		if ix.Unique {
			out = append(out, ix.Fields)
		}
	}
	return out
}
