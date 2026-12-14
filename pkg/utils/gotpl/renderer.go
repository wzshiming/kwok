/*
Copyright 2022 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gotpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/template"

	utilsmaps "sigs.k8s.io/kwok/pkg/utils/maps"
	"sigs.k8s.io/kwok/pkg/utils/pools"
	"sigs.k8s.io/kwok/pkg/utils/yaml"
)

// FuncMap is a map of functions that can be used in templates.
type FuncMap = template.FuncMap

// Renderer is a template Renderer interface.
// It can render a template with the given text and original object.
type Renderer interface {
	ToText(text string, original any) ([]byte, error)
	ToJSON(text string, original any) ([]byte, error)
}

// renderer is a template renderer.
type renderer struct {
	cache      utilsmaps.SyncMap[string, *template.Template]
	bufferPool *pools.Pool[*bytes.Buffer]
	funcMap    template.FuncMap
}

// NewRenderer creates a new renderer.
func NewRenderer(funcMap FuncMap) Renderer {
	return &renderer{
		funcMap: funcMap,
		bufferPool: pools.NewPool(func() *bytes.Buffer {
			return bytes.NewBuffer(make([]byte, 4*1024))
		}),
	}
}

func (r *renderer) render(buf *bytes.Buffer, text string, original any) error {
	text = strings.TrimSpace(text)
	temp, ok := r.cache.Load(text)
	if !ok {
		var err error
		temp, err = template.New("_").
			Funcs(genericFuncs).
			Funcs(defaultFuncs).
			Funcs(r.funcMap).
			Parse(text)
		if err != nil {
			return fmt.Errorf("build template: %w", err)
		}
		r.cache.Store(text, temp)
	}

	var data any
	if d, ok := original.(*Data); ok {
		data = d.value
	} else {
		d, err := newData(buf, original)
		if err != nil {
			return err
		}
		data = d
	}

	buf.Reset()
	err := temp.Execute(buf, data)
	if err != nil {
		return fmt.Errorf("gotpl execute: %w", err)
	}
	return nil
}

// Data is the original object pre-converted into the form used by templates.
// Converting an object requires a full JSON round trip, so when the same
// object is rendered by several templates, convert it once with NewData
// or NewDataFromJSON and pass the *Data to the Renderer instead.
type Data struct {
	value any
}

// NewData converts the original object into template data.
func NewData(original any) (*Data, error) {
	if d, ok := original.(*Data); ok {
		return d, nil
	}
	v, err := newData(bytes.NewBuffer(nil), original)
	if err != nil {
		return nil, err
	}
	return &Data{value: v}, nil
}

// NewDataFromJSON converts the JSON encoding of an object into template data.
func NewDataFromJSON(raw []byte) (*Data, error) {
	v, err := decodeData(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return &Data{value: v}, nil
}

func newData(buf *bytes.Buffer, original any) (any, error) {
	buf.Reset()
	err := json.NewEncoder(buf).Encode(original)
	if err != nil {
		return nil, fmt.Errorf("json encoding: %w", err)
	}
	return decodeData(buf)
}

func decodeData(r io.Reader) (any, error) {
	var data any
	decoder := json.NewDecoder(r)
	decoder.UseNumber()
	err := decoder.Decode(&data)
	if err != nil {
		return nil, fmt.Errorf("json decoding: %w", err)
	}
	return data, nil
}

// ToText renders the template with the given text and original object.
func (r *renderer) ToText(text string, original any) ([]byte, error) {
	buf := r.bufferPool.Get()
	defer r.bufferPool.Put(buf)

	err := r.render(buf, text, original)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, buf.String())
	}
	return slices.Clone(buf.Bytes()), nil
}

// ToJSON renders the template with the given text and original object and converts the result to JSON.
func (r *renderer) ToJSON(text string, original any) ([]byte, error) {
	buf := r.bufferPool.Get()
	defer r.bufferPool.Put(buf)

	err := r.render(buf, text, original)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, buf.String())
	}

	out, err := yaml.YAMLToJSON(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, buf.String())
	}
	return out, nil
}
