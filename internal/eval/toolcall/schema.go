package toolcall

import "bytes"

// Tool is one offered tool in the OpenAI shape.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function is a tool's name, what it does and the arguments it takes.
type Function struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  Schema `json:"parameters"`
}

// Schema is the part of JSON Schema the tools use. Every property is required
// and no other is allowed, so a right call has no choice of what to leave out.
type Schema struct {
	Type                 string     `json:"type"`
	Description          string     `json:"description,omitempty"`
	Enum                 []string   `json:"enum,omitempty"`
	Items                *Schema    `json:"items,omitempty"`
	Properties           Properties `json:"properties,omitempty"`
	Required             []string   `json:"required,omitempty"`
	AdditionalProperties *bool      `json:"additionalProperties,omitempty"`
}

// Property is one named argument.
type Property struct {
	Name string
	Schema
}

// Properties are the arguments in the order they were declared, which is the
// order a chat template prints them in.
type Properties []Property

// MarshalJSON writes the properties as an object that keeps their order.
func (ps Properties) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, p := range ps {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(encode(p.Name))
		b.WriteByte(':')
		b.WriteString(encode(p.Schema))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func tool(name, desc string, ps ...Property) Tool {
	return Tool{Type: "function", Function: Function{Name: name, Description: desc, Parameters: closedObject("", ps...)}}
}

func closedObject(desc string, ps ...Property) Schema {
	closed := false
	s := Schema{Type: "object", Description: desc, Properties: ps, AdditionalProperties: &closed}
	for _, p := range ps {
		s.Required = append(s.Required, p.Name)
	}
	return s
}

func str(name, desc string) Property {
	return Property{name, Schema{Type: "string", Description: desc}}
}
func integer(name, desc string) Property {
	return Property{name, Schema{Type: "integer", Description: desc}}
}
func num(name, desc string) Property {
	return Property{name, Schema{Type: "number", Description: desc}}
}
func boolean(name, desc string) Property {
	return Property{name, Schema{Type: "boolean", Description: desc}}
}
func enum(name, desc string, values ...string) Property {
	return Property{name, Schema{Type: "string", Description: desc, Enum: values}}
}
func obj(name, desc string, ps ...Property) Property {
	return Property{name, closedObject(desc, ps...)}
}
func list(name, desc string, of Schema) Property {
	return Property{name, Schema{Type: "array", Description: desc, Items: &of}}
}
