package resource

import (
	"bytes"
	"text/template"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
)

type Template struct {
	Name       string
	Template   string
	Parameters interface{}
}

func (t Template) getYaml() ([]byte, error) {
	tmpl, err := template.New(t.Name).Parse(t.Template)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	err = tmpl.Execute(&buffer, t.Parameters)
	if err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

var decoder = yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)

// Render authors intent without contacting an API server.
func (t Template) Render() (*unstructured.Unstructured, error) {
	raw, err := t.getYaml()
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	_, _, err = decoder.Decode(raw, nil, obj)
	if err != nil {
		return nil, err
	}
	return obj, nil
}
