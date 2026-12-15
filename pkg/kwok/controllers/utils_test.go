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
	"reflect"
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
			pool := newIPPool(tt.fields.cidr, false)
			if got, _ := pool.new(); got != tt.want {
				t.Errorf("new() = %v, want %v", got, tt.want)
			}
		})
	}
}

func getN(t *testing.T, pool *ipPool, n int) []string {
	t.Helper()
	ips := make([]string, 0, n)
	for range n {
		ip, err := pool.Get()
		if err != nil {
			t.Fatalf("Get() #%d: unexpected error: %v", len(ips)+1, err)
		}
		ips = append(ips, ip)
	}
	return ips
}

func Test_ipPool_legacyOverflow(t *testing.T) {
	cidr, _ := utilsnet.ParseCIDR("10.0.0.0/30")
	pool := newIPPool(cidr, false)

	got := getN(t, pool, 6)
	want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4", "10.0.0.5", "10.0.0.6"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Get() = %v, want %v", got, want)
	}
}

func Test_ipPool_strict(t *testing.T) {
	tests := []struct {
		name string
		cidr string
		want []string
	}{
		{
			name: "ipv4 /30 skips network and broadcast",
			cidr: "10.0.0.0/30",
			want: []string{"10.0.0.1", "10.0.0.2"},
		},
		{
			name: "ipv4 /29",
			cidr: "10.0.0.8/29",
			want: []string{"10.0.0.9", "10.0.0.10", "10.0.0.11", "10.0.0.12", "10.0.0.13", "10.0.0.14"},
		},
		{
			name: "ipv4 /31 has no broadcast",
			cidr: "10.0.0.0/31",
			want: []string{"10.0.0.1"},
		},
		{
			name: "ipv6 /126 has no broadcast",
			cidr: "fd00::/126",
			want: []string{"fd00::1", "fd00::2", "fd00::3"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cidr, _ := utilsnet.ParseCIDR(tt.cidr)
			pool := newIPPool(cidr, true)

			got := getN(t, pool, len(tt.want))
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Get() = %v, want %v", got, tt.want)
			}

			// Exhausted, and stays exhausted.
			for range 3 {
				ip, err := pool.Get()
				if !errors.Is(err, errPodIPExhausted) {
					t.Fatalf("Get() = %q, %v, want errPodIPExhausted", ip, err)
				}
				if !shouldRetry(err) {
					t.Fatalf("shouldRetry(%v) = false, want true", err)
				}
			}

			// A released IP is handed out again, and only that one.
			released := tt.want[len(tt.want)-1]
			pool.Put(released)
			ip, err := pool.Get()
			if err != nil || ip != released {
				t.Fatalf("Get() after Put(%q) = %q, %v", released, ip, err)
			}
			if _, err := pool.Get(); !errors.Is(err, errPodIPExhausted) {
				t.Fatalf("Get() = %v, want errPodIPExhausted", err)
			}
		})
	}
}

func Test_ipPool_strictSkipsUsed(t *testing.T) {
	cidr, _ := utilsnet.ParseCIDR("10.0.0.0/29")
	pool := newIPPool(cidr, true)
	// Already assigned before the controller started.
	pool.Use("10.0.0.2")
	pool.Use("10.0.0.5")
	// Outside the CIDR: ignored.
	pool.Use("10.0.0.9")

	got := getN(t, pool, 4)
	want := []string{"10.0.0.1", "10.0.0.3", "10.0.0.4", "10.0.0.6"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Get() = %v, want %v", got, want)
	}
	if _, err := pool.Get(); !errors.Is(err, errPodIPExhausted) {
		t.Fatalf("Get() = %v, want errPodIPExhausted", err)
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
