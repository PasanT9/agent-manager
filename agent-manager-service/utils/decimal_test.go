// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package utils

import (
	"math/big"
	"testing"
)

func TestDecimalGreater(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"compares values, not text", "80.14", "9.99", true},
		{"lower", "9.99", "80.14", false},
		{"equal with different scale", "12.5", "12.50", false},
		{"exact where floats would not be", "0.30", "0.1", true},
		{"an unreadable value counts as zero", "1.00", "n/a", true},
		{"both unreadable", "x", "y", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DecimalGreater(tt.a, tt.b); got != tt.want {
				t.Errorf("DecimalGreater(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func TestUSDString(t *testing.T) {
	tests := []struct {
		in   *big.Rat
		want string
	}{
		{new(big.Rat), "0.00"},
		{big.NewRat(31240, 100), "312.40"},
		{big.NewRat(1, 3), "0.333333"},
		{big.NewRat(5, 1000), "0.005"},
		{big.NewRat(12, 1), "12.00"},
	}
	for _, tt := range tests {
		if got := USDString(tt.in); got != tt.want {
			t.Errorf("USDString(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
