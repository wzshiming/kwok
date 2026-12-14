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

package controllers

import (
	"encoding/json"
	"errors"
	"sync"
	"syscall"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func Test_ipPool_new(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		want string
	}{
		{
			name: "test ipPool get new ip",
			cidr: "172.30.40.0/24",
			want: "172.30.40.1",
		},
		{
			name: "test ipPool get new ipv6 ip",
			cidr: "2001:db8::/64",
			want: "2001:db8::1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix, err := parseIPPoolPrefix(tt.cidr)
			if err != nil {
				t.Fatal(err)
			}
			pool := newIPPool(prefix)
			got, err := pool.Get()
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Get() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_ipPool_exhausted(t *testing.T) {
	prefix, _ := parseIPPoolPrefix("10.0.0.0/30")
	pool := newIPPool(prefix)
	want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for _, w := range want {
		got, err := pool.Get()
		if err != nil {
			t.Fatal(err)
		}
		if got != w {
			t.Fatalf("Get() = %v, want %v", got, w)
		}
	}
	if got, err := pool.Get(); err == nil {
		t.Fatalf("expected exhausted error, got %v", got)
	}

	// Out of range IPs are ignored
	pool.Put("10.0.0.4")
	if _, err := pool.Get(); err == nil {
		t.Fatal("expected exhausted error")
	}

	pool.Put("10.0.0.2")
	got, err := pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.0.0.2" {
		t.Fatalf("Get() = %v, want 10.0.0.2", got)
	}
}

func Test_ipPool_use(t *testing.T) {
	prefix, _ := parseIPPoolPrefix("10.0.0.0/24")
	pool := newIPPool(prefix)
	pool.Use("10.0.0.1")
	pool.Use("10.0.0.2")
	got, err := pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	if got != "10.0.0.3" {
		t.Fatalf("Get() = %v, want 10.0.0.3", got)
	}

	// Released then marked as used again must not be handed out twice.
	pool.Put("10.0.0.1")
	pool.Use("10.0.0.1")
	got, _ = pool.Get()
	if got != "10.0.0.4" {
		t.Fatalf("Get() = %v, want 10.0.0.4", got)
	}
}

func Test_ipPool_concurrent(t *testing.T) {
	c := &PodController{}
	const n = 200
	var wg sync.WaitGroup
	ips := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pool, err := c.ipPool("10.0.0.0/16")
			if err != nil {
				t.Error(err)
				return
			}
			ips[i], err = pool.Get()
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	seen := map[string]struct{}{}
	for _, ip := range ips {
		if _, ok := seen[ip]; ok {
			t.Fatalf("duplicate ip %s", ip)
		}
		seen[ip] = struct{}{}
	}
}

func genResource(resource string) schema.GroupResource {
	return schema.GroupResource{Group: "", Resource: resource}
}

func Test_shouldRetry(t *testing.T) {
	var testCases = []struct {
		name     string
		input    error
		expected bool
	}{
		{
			name:     "connection refused error",
			input:    syscall.ECONNREFUSED,
			expected: true,
		},
		{
			name:     "too many request error",
			input:    apierrors.NewTooManyRequests("foo", 1),
			expected: true,
		},
		{
			name:     "resource not found error",
			input:    apierrors.NewNotFound(genResource("foo"), "bar"),
			expected: false,
		},
		{
			name:     "resource conflict error",
			input:    apierrors.NewConflict(genResource("foo"), "bar", errors.New("message")),
			expected: false,
		},
		{
			name:     "marshal error",
			input:    &json.UnsupportedTypeError{},
			expected: false,
		},
		{
			name:     "unknown error",
			input:    errors.New("an weird error"),
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if shouldRetry(tc.input) != tc.expected {
				t.Errorf("expected: %t", tc.expected)
			}
		})
	}
}
