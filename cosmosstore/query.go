package cosmosstore

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/ownlabs-dev/ablage"
)

// Cosmos DB refuses query text (parameters included) over 512 KB. Long In
// lists beyond this budget are narrowed to the range of their values on
// the server and filtered exactly on the client.
const queryBudget = 400 << 10

// inlineIn is the longest In list written as IN (...); longer lists are
// one array parameter.
const inlineIn = 64

// builder renders a checked condition as Cosmos SQL. Values are always
// parameters; field names are validated by ablage (namePattern) and quoted
// as property names.
type builder struct {
	t      ablage.Table
	params []azcosmos.QueryParameter
	// exact is false if the rendered condition is only a superset of the
	// condition: the rows must then be filtered with Cond.Match.
	exact bool
}

func newBuilder(t ablage.Table) *builder { return &builder{t: t, exact: true} }

func (b *builder) param(v any) string {
	name := fmt.Sprintf("@p%d", len(b.params))
	b.params = append(b.params, azcosmos.QueryParameter{Name: name, Value: v})
	return name
}

func (b *builder) encoded(field string, v any) json.RawMessage {
	if field == "id" {
		return encode(ablage.String, v)
	}
	f, _ := b.t.Field(field)
	return encode(f.Type, v)
}

func path(field string) string {
	if field == "id" {
		return `c["r"]`
	}
	return `c["v"]["` + field + `"]`
}

// where renders the condition. Every leaf is true or false, never
// undefined (Cosmos compares NULL with a string as undefined, and NOT
// undefined is undefined), so Not works as Cond.Match.
func (b *builder) where(c ablage.Cond) string {
	// Long In lists first take the budget from the rest.
	big := map[*ablage.Cond]bool{}
	var mark func(c *ablage.Cond)
	var total int
	mark = func(c *ablage.Cond) {
		if c.Op == ablage.OpIn {
			n := 0
			for _, v := range c.Value.([]any) {
				n += len(b.encoded(c.Field, v)) + 1
			}
			total += n
			if total > queryBudget {
				big[c] = true
			}
		}
		for i := range c.Conds {
			mark(&c.Conds[i])
		}
	}
	mark(&c)
	return b.render(&c, false, big)
}

func (b *builder) render(c *ablage.Cond, negated bool, big map[*ablage.Cond]bool) string {
	p := ""
	if c.Field != "" {
		p = path(c.Field)
	}
	notNull := "(IS_DEFINED(" + p + ") AND NOT IS_NULL(" + p + "))"
	switch c.Op {
	case ablage.OpAll:
		return "true"
	case ablage.OpAnd, ablage.OpOr:
		if len(c.Conds) == 0 {
			if c.Op == ablage.OpAnd {
				return "true"
			}
			return "false"
		}
		op := " AND "
		if c.Op == ablage.OpOr {
			op = " OR "
		}
		parts := make([]string, len(c.Conds))
		for i := range c.Conds {
			parts[i] = b.render(&c.Conds[i], negated, big)
		}
		return "(" + strings.Join(parts, op) + ")"
	case ablage.OpNot:
		return "(NOT " + b.render(&c.Conds[0], !negated, big) + ")"
	case ablage.OpNull:
		return "(NOT IS_DEFINED(" + p + ") OR IS_NULL(" + p + "))"
	case ablage.OpIn:
		list := c.Value.([]any)
		if len(list) == 0 {
			return "false"
		}
		if big[c] {
			// A superset: under an odd number of Not the leaf must become
			// false so that its negation is true; otherwise the range of
			// the values.
			b.exact = false
			if negated {
				return "false"
			}
			lo := b.param(b.encoded(c.Field, list[0]))
			hi := b.param(b.encoded(c.Field, list[len(list)-1]))
			return "(" + notNull + " AND " + p + " >= " + lo + " AND " + p + " <= " + hi + ")"
		}
		if len(list) <= inlineIn {
			names := make([]string, len(list))
			for i, v := range list {
				names[i] = b.param(b.encoded(c.Field, v))
			}
			return "(" + notNull + " AND " + p + " IN (" + strings.Join(names, ", ") + "))"
		}
		vals := make([]json.RawMessage, len(list))
		for i, v := range list {
			vals[i] = b.encoded(c.Field, v)
		}
		return "(" + notNull + " AND ARRAY_CONTAINS(" + b.param(vals) + ", " + p + "))"
	case ablage.OpPrefix:
		// Encoded strings are the strings themselves.
		return "(" + notNull + " AND STARTSWITH(" + p + ", " + b.param(c.Value.(string)) + ", false))"
	}
	v := b.param(b.encoded(c.Field, c.Value))
	switch c.Op {
	case ablage.OpEq:
		return "(" + notNull + " AND " + p + " = " + v + ")"
	case ablage.OpNe:
		return "(NOT " + notNull + " OR " + p + " != " + v + ")"
	case ablage.OpLt:
		return "(" + notNull + " AND " + p + " < " + v + ")"
	case ablage.OpLte:
		return "(" + notNull + " AND " + p + " <= " + v + ")"
	case ablage.OpGt:
		return "(" + notNull + " AND " + p + " > " + v + ")"
	case ablage.OpGte:
		return "(" + notNull + " AND " + p + " >= " + v + ")"
	}
	panic(fmt.Sprintf("cosmosstore: operator %d", c.Op))
}

// orderBy renders the order of a checked query (which ends with id).
// NULL sorts first in Cosmos DB, as in ablage.
func orderBy(q ablage.Query) string {
	if len(q.OrderBy) == 0 {
		return ""
	}
	parts := make([]string, len(q.OrderBy))
	for i, o := range q.OrderBy {
		dir := " ASC"
		if o.Desc {
			dir = " DESC"
		}
		parts[i] = path(o.Field) + dir
	}
	return " ORDER BY " + strings.Join(parts, ", ")
}
