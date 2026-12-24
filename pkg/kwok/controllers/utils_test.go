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
	"net"
	"syscall"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilsnet "sigs.k8s.io/kwok/pkg/utils/net"
)

func Test_ipPool_new(t *testing.T) {
	testCIDR := "172.30.40.0/24"
	netCIDR, _ := utilsnet.ParseCIDR(testCIDR)
	type fields struct {
		cidr  *net.IPNet
		index uint64
	}
	tests := []struct {
		name   string
		fields fields
		want   string
	}{
		{
			name: "test ipPool get new ip",
			fields: fields{
				cidr:  netCIDR,
				index: 0,
			},
			want: "172.30.40.1",
		},
		{
			name: "test ipPool get new ipv6 ip",
			fields: fields{
				cidr: func() *net.IPNet {
					cidr, _ := utilsnet.ParseCIDR("2001:db8::/64")
					return cidr
				}(),
				index: 0,
			},
			want: "2001:db8::1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := newIPPool(tt.fields.cidr)
			if got := pool.new(); got != tt.want {
				t.Errorf("new() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_ipPool_Use(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		do   func(pool *ipPool)
		want string
	}{
		{
			name: "skip the used ip",
			cidr: "172.30.40.0/24",
			do: func(pool *ipPool) {
				pool.Use("172.30.40.1")
				pool.Use("172.30.40.2")
			},
			want: "172.30.40.3",
		},
		{
			name: "skip the used ip that was put back before",
			cidr: "172.30.40.0/24",
			do: func(pool *ipPool) {
				pool.Put(pool.Get())
				pool.Use("172.30.40.1")
			},
			want: "172.30.40.2",
		},
		{
			name: "reuse the used ip after it is put back",
			cidr: "172.30.40.0/24",
			do: func(pool *ipPool) {
				pool.Use("172.30.40.1")
				pool.Use("172.30.40.2")
				pool.Put("172.30.40.2")
			},
			want: "172.30.40.2",
		},
		{
			name: "ignore the ip out of the cidr",
			cidr: "172.30.40.0/24",
			do: func(pool *ipPool) {
				pool.Use("172.30.41.1")
				pool.Put("172.30.41.2")
				pool.Use("not an ip")
			},
			want: "172.30.40.1",
		},
		{
			name: "skip the used ipv6 ip in another form",
			cidr: "2001:db8::/64",
			do: func(pool *ipPool) {
				pool.Use("2001:0db8:0000:0000:0000:0000:0000:0001")
			},
			want: "2001:db8::2",
		},
		{
			name: "reuse the ipv6 ip put back in another form",
			cidr: "2001:db8::/64",
			do: func(pool *ipPool) {
				pool.Use("2001:db8::1")
				pool.Use("2001:db8::2")
				pool.Put("2001:0db8:0000:0000:0000:0000:0000:0002")
			},
			want: "2001:db8::2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cidr, err := utilsnet.ParseCIDR(tt.cidr)
			if err != nil {
				t.Fatal(err)
			}
			pool := newIPPool(cidr)
			tt.do(pool)
			if got := pool.Get(); got != tt.want {
				t.Errorf("Get() = %v, want %v", got, tt.want)
			}
		})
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
