package main

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
)

type introspectionTypeRef struct {
	Kind   string                `json:"kind"`
	Name   *string               `json:"name"`
	OfType *introspectionTypeRef `json:"ofType"`
}

type introspectionInputValue struct {
	Name              string               `json:"name"`
	Description       *string              `json:"description"`
	Type              introspectionTypeRef `json:"type"`
	DefaultValue      *string              `json:"defaultValue"`
	IsDeprecated      bool                 `json:"isDeprecated"`
	DeprecationReason *string              `json:"deprecationReason"`
}

type introspectionField struct {
	Name              string                    `json:"name"`
	Description       *string                   `json:"description"`
	Args              []introspectionInputValue `json:"args"`
	Type              introspectionTypeRef      `json:"type"`
	IsDeprecated      bool                      `json:"isDeprecated"`
	DeprecationReason *string                   `json:"deprecationReason"`
}

type introspectionEnumValue struct {
	Name              string  `json:"name"`
	Description       *string `json:"description"`
	IsDeprecated      bool    `json:"isDeprecated"`
	DeprecationReason *string `json:"deprecationReason"`
}

type introspectionFullType struct {
	Kind          string                    `json:"kind"`
	Name          string                    `json:"name"`
	Description   *string                   `json:"description"`
	Fields        []introspectionField      `json:"fields"`
	InputFields   []introspectionInputValue `json:"inputFields"`
	Interfaces    []introspectionTypeRef    `json:"interfaces"`
	EnumValues    []introspectionEnumValue  `json:"enumValues"`
	PossibleTypes []introspectionTypeRef    `json:"possibleTypes"`
}

const fullTypeFields = `
  kind
  name
  description
  fields(includeDeprecated: true) {
    name
    description
    args(includeDeprecated: true) {
      name
      description
      defaultValue
      isDeprecated
      deprecationReason
      type { ...TypeRef }
    }
    type { ...TypeRef }
    isDeprecated
    deprecationReason
  }
  inputFields(includeDeprecated: true) {
    name
    description
    defaultValue
    isDeprecated
    deprecationReason
    type { ...TypeRef }
  }
  interfaces { ...TypeRef }
  enumValues(includeDeprecated: true) {
    name
    description
    isDeprecated
    deprecationReason
  }
  possibleTypes { ...TypeRef }
`

const typeRefFragment = `
fragment TypeRef on __Type {
  kind
  name
  ofType {
    kind
    name
    ofType {
      kind
      name
      ofType {
        kind
        name
        ofType {
          kind
          name
          ofType {
            kind
            name
            ofType {
              kind
              name
            }
          }
        }
      }
    }
  }
}
`

var builtinScalars = map[string]bool{
	"String":  true,
	"Int":     true,
	"Float":   true,
	"Boolean": true,
	"ID":      true,
}

func printSDL(ctx context.Context, w io.Writer, names []string) error {
	if len(names) > 0 {
		for i, name := range names {
			found, err := query[struct {
				Type *introspectionFullType `json:"__type"`
			}](ctx, `query ($name: String!) { __type(name: $name) {`+fullTypeFields+`} }`+typeRefFragment, map[string]any{"name": name})
			if err != nil {
				return err
			}
			if found.Type == nil {
				return fmt.Errorf("Type %q was not found", name)
			}
			if i > 0 {
				fmt.Fprintln(w)
			}
			writeTypeSDL(w, *found.Type)
		}
		return nil
	}

	found, err := query[struct {
		Schema struct {
			QueryType        *struct{ Name string }  `json:"queryType"`
			MutationType     *struct{ Name string }  `json:"mutationType"`
			SubscriptionType *struct{ Name string }  `json:"subscriptionType"`
			Types            []introspectionFullType `json:"types"`
		} `json:"__schema"`
	}](ctx, `{ __schema { queryType { name } mutationType { name } subscriptionType { name } types {`+fullTypeFields+`} } }`+typeRefFragment, nil)
	if err != nil {
		return err
	}

	wrote := false
	if found.Schema.QueryType != nil || found.Schema.MutationType != nil || found.Schema.SubscriptionType != nil {
		fmt.Fprintln(w, "schema {")
		if found.Schema.QueryType != nil {
			fmt.Fprintf(w, "  query: %s\n", found.Schema.QueryType.Name)
		}
		if found.Schema.MutationType != nil {
			fmt.Fprintf(w, "  mutation: %s\n", found.Schema.MutationType.Name)
		}
		if found.Schema.SubscriptionType != nil {
			fmt.Fprintf(w, "  subscription: %s\n", found.Schema.SubscriptionType.Name)
		}
		fmt.Fprintln(w, "}")
		wrote = true
	}

	types := make([]introspectionFullType, 0, len(found.Schema.Types))
	for _, t := range found.Schema.Types {
		if strings.HasPrefix(t.Name, "__") || (t.Kind == "SCALAR" && builtinScalars[t.Name]) {
			continue
		}
		types = append(types, t)
	}
	slices.SortFunc(types, func(a, b introspectionFullType) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, t := range types {
		if wrote {
			fmt.Fprintln(w)
		}
		writeTypeSDL(w, t)
		wrote = true
	}
	return nil
}

func writeTypeSDL(w io.Writer, t introspectionFullType) {
	writeDescription(w, "", t.Description)
	switch t.Kind {
	case "SCALAR":
		fmt.Fprintf(w, "scalar %s\n", t.Name)
	case "ENUM":
		fmt.Fprintf(w, "enum %s {\n", t.Name)
		for _, v := range t.EnumValues {
			writeDescription(w, "  ", v.Description)
			fmt.Fprintf(w, "  %s%s\n", v.Name, deprecatedDirective(v.IsDeprecated, v.DeprecationReason))
		}
		fmt.Fprintln(w, "}")
	case "UNION":
		members := make([]string, 0, len(t.PossibleTypes))
		for _, p := range t.PossibleTypes {
			if p.Name != nil {
				members = append(members, *p.Name)
			}
		}
		fmt.Fprintf(w, "union %s = %s\n", t.Name, strings.Join(members, " | "))
	case "INPUT_OBJECT":
		fmt.Fprintf(w, "input %s {\n", t.Name)
		for _, f := range t.InputFields {
			writeDescription(w, "  ", f.Description)
			fmt.Fprintf(w, "  %s\n", formatInputValue(f))
		}
		fmt.Fprintln(w, "}")
	case "INTERFACE", "OBJECT":
		keyword := "type"
		if t.Kind == "INTERFACE" {
			keyword = "interface"
		}
		header := keyword + " " + t.Name
		if len(t.Interfaces) > 0 {
			ifaces := make([]string, 0, len(t.Interfaces))
			for _, iface := range t.Interfaces {
				if iface.Name != nil {
					ifaces = append(ifaces, *iface.Name)
				}
			}
			if len(ifaces) > 0 {
				header += " implements " + strings.Join(ifaces, " & ")
			}
		}
		fmt.Fprintf(w, "%s {\n", header)
		for _, f := range t.Fields {
			writeDescription(w, "  ", f.Description)
			args := ""
			if len(f.Args) > 0 {
				parts := make([]string, len(f.Args))
				for i, a := range f.Args {
					parts[i] = formatInputValue(a)
				}
				args = "(" + strings.Join(parts, ", ") + ")"
			}
			fmt.Fprintf(w, "  %s%s: %s%s\n", f.Name, args, formatTypeRef(&f.Type), deprecatedDirective(f.IsDeprecated, f.DeprecationReason))
		}
		fmt.Fprintln(w, "}")
	}
}

func formatInputValue(v introspectionInputValue) string {
	out := v.Name + ": " + formatTypeRef(&v.Type)
	if v.DefaultValue != nil {
		out += " = " + *v.DefaultValue
	}
	return out + deprecatedDirective(v.IsDeprecated, v.DeprecationReason)
}

func formatTypeRef(ref *introspectionTypeRef) string {
	if ref == nil {
		return ""
	}
	switch ref.Kind {
	case "NON_NULL":
		return formatTypeRef(ref.OfType) + "!"
	case "LIST":
		return "[" + formatTypeRef(ref.OfType) + "]"
	default:
		if ref.Name != nil {
			return *ref.Name
		}
		return ""
	}
}

func writeDescription(w io.Writer, indent string, desc *string) {
	if desc == nil {
		return
	}
	text := strings.TrimSpace(*desc)
	if text == "" {
		return
	}
	text = strings.Join(strings.Fields(text), " ")
	fmt.Fprintf(w, "%s%q\n", indent, text)
}

func deprecatedDirective(deprecated bool, reason *string) string {
	if !deprecated {
		return ""
	}
	if reason == nil || strings.TrimSpace(*reason) == "" || strings.TrimSpace(*reason) == "No longer supported" {
		return " @deprecated"
	}
	return fmt.Sprintf(" @deprecated(reason: %q)", strings.Join(strings.Fields(*reason), " "))
}

// isMutation reports whether a GraphQL document begins with a mutation operation.
func isMutation(document string) bool {
	s := document
	for len(s) > 0 {
		switch s[0] {
		case ' ', '\t', '\r', '\n', ',':
			s = s[1:]
		case '#':
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
			} else {
				return false
			}
		default:
			if !strings.HasPrefix(s, "mutation") {
				return false
			}
			if len(s) == len("mutation") {
				return true
			}
			next := s[len("mutation")]
			return !(next >= 'a' && next <= 'z' || next >= 'A' && next <= 'Z' || next >= '0' && next <= '9' || next == '_')
		}
	}
	return false
}
