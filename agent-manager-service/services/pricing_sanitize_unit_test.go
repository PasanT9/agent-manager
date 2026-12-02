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

package services

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

func rowOf(t *testing.T, p *SanitizedPricing, model string) (provider, in, out, cached *string) {
	t.Helper()
	for _, r := range p.Rows {
		if r.Model == model {
			return r.Provider, r.InputPerMillion, r.OutputPerMillion, r.CachedInputPerMillion
		}
	}
	require.Failf(t, "model not kept", "%s is not in the sanitized rows", model)
	return nil, nil, nil, nil
}

func TestSanitizePricing_ConvertsPerTokenToPerMillionExactly(t *testing.T) {
	body := `{
		"gpt-4.1": {"provider": "openai", "input_cost_per_token": 2e-06, "output_cost_per_token": 8e-06,
			"cache_read_input_token_cost": 5e-07, "max_input_tokens": 1047576, "mode": "chat"},
		"claude-sonnet-4-5": {"provider": "anthropic", "input_cost_per_token": 3e-06, "output_cost_per_token": 1.5e-05,
			"cache_read_input_token_cost": 3e-07},
		"gemini-2.5-flash": {"provider": "gemini", "input_cost_per_token": 3e-07, "output_cost_per_token": 2.5e-06},
		"text-embedding-3-large": {"provider": "openai", "input_cost_per_token": 1.3e-07},
		"free-model": {"input_cost_per_token": 0, "output_cost_per_token": 0}
	}`
	got, err := SanitizePricing([]byte(body))
	require.NoError(t, err)

	assert.Equal(t, 5, got.Sent)
	assert.Zero(t, got.Skipped)

	provider, in, out, cached := rowOf(t, got, "gpt-4.1")
	assert.Equal(t, strPtr("openai"), provider)
	assert.Equal(t, strPtr("2.00"), in)
	assert.Equal(t, strPtr("8.00"), out)
	assert.Equal(t, strPtr("0.50"), cached)

	_, in, out, cached = rowOf(t, got, "claude-sonnet-4-5")
	assert.Equal(t, strPtr("3.00"), in)
	assert.Equal(t, strPtr("15.00"), out)
	assert.Equal(t, strPtr("0.30"), cached)

	_, in, out, cached = rowOf(t, got, "gemini-2.5-flash")
	assert.Equal(t, strPtr("0.30"), in)
	assert.Equal(t, strPtr("2.50"), out)
	assert.Nil(t, cached, "a price the file lacks stays unset")

	_, in, out, _ = rowOf(t, got, "text-embedding-3-large")
	assert.Equal(t, strPtr("0.13"), in)
	assert.Nil(t, out)

	provider, in, out, _ = rowOf(t, got, "free-model")
	assert.Nil(t, provider)
	assert.Equal(t, strPtr("0.00"), in)
	assert.Equal(t, strPtr("0.00"), out)

	// Rows come sorted by model.
	models := make([]string, len(got.Rows))
	for i, r := range got.Rows {
		models[i] = r.Model
	}
	assert.IsIncreasing(t, models)
}

func TestSanitizePricing_PriceIsNeverRounded(t *testing.T) {
	price := func(value string) *string {
		got, err := SanitizePricing([]byte(`{"m": {"input_cost_per_token": ` + value + `}}`))
		require.NoError(t, err)
		_, in, _, _ := rowOf(t, got, "m")
		return in
	}
	assert.Equal(t, strPtr("1.375"), price("1.375e-06"))
	assert.Equal(t, strPtr("0.0123"), price("1.23e-08"), "decimals grow past 2 until the value is exact")
	assert.Equal(t, strPtr("0.000001"), price("1e-12"))
	assert.Equal(t, strPtr("1000000000.00"), price("1000"), "1000 per token is the largest accepted")
	assert.Nil(t, price("1.23456789012345678901234567e-10"), "no exact decimal within 24 places is nil, not a rounded price")
}

func TestSanitizePricing_BadValueEmptiesOnlyThatField(t *testing.T) {
	body := `{"gpt-4.1": {
		"provider": 7,
		"input_cost_per_token": "2e-06",
		"output_cost_per_token": -8e-06,
		"cache_read_input_token_cost": 5e-07
	}, "claude-opus-4": {
		"provider": "anthropic",
		"input_cost_per_token": 1001,
		"output_cost_per_token": 1e-200,
		"cache_read_input_token_cost": 1.00000000000000000000000000000000000000001e-07
	}, "gemini-2.5-pro": {"provider": "gemini", "input_cost_per_token": true, "output_cost_per_token": null}}`
	got, err := SanitizePricing([]byte(body))
	require.NoError(t, err)

	provider, in, out, cached := rowOf(t, got, "gpt-4.1")
	assert.Nil(t, provider, "a provider that is not text")
	assert.Nil(t, in, "a price written as text")
	assert.Nil(t, out, "a negative price")
	assert.Equal(t, strPtr("0.50"), cached, "the good field is kept")

	_, in, out, cached = rowOf(t, got, "claude-opus-4")
	assert.Nil(t, in, "above 1000 per token")
	assert.Nil(t, out, "an exponent beyond 100")
	assert.Nil(t, cached, "number text over 40 characters")

	_, in, out, _ = rowOf(t, got, "gemini-2.5-pro")
	assert.Nil(t, in)
	assert.Nil(t, out)
}

func TestSanitizePricing_Provider(t *testing.T) {
	long := strings.Repeat("p", pricingMaxProviderLength+1)
	body := `{"a": {"provider": "  openai  "}, "b": {"provider": "` + long + `"}, "c": {"provider": "  "}, "d": {"provider": "open\u0007ai"}, "e": {}}`
	got, err := SanitizePricing([]byte(body))
	require.NoError(t, err)
	provider, _, _, _ := rowOf(t, got, "a")
	assert.Equal(t, strPtr("openai"), provider, "trimmed")
	for _, m := range []string{"b", "c", "d", "e"} {
		provider, _, _, _ = rowOf(t, got, m)
		assert.Nil(t, provider, m)
	}
}

func TestSanitizePricing_SkipsBadKeysAndEntries(t *testing.T) {
	longName := strings.Repeat("m", pricingMaxModelLength+1)
	body := `{
		"gpt-4.1": {"provider": "openai", "input_cost_per_token": 2e-06},
		"  gpt-4.1": {"provider": "azure", "input_cost_per_token": 9e-06},
		"": {"input_cost_per_token": 1e-06},
		"   ": {"input_cost_per_token": 1e-06},
		"bad\u0000name": {"input_cost_per_token": 1e-06},
		"` + longName + `": {"input_cost_per_token": 1e-06},
		"sample_spec": "documentation, not a model",
		"claude-opus-4": [1, 2],
		"o3": null,
		"gpt-4o-mini": {"provider": "openai", "input_cost_per_token": 1.5e-07}
	}`
	got, err := SanitizePricing([]byte(body))
	require.NoError(t, err)

	assert.Equal(t, 10, got.Sent)
	assert.Equal(t, 8, got.Skipped)
	require.Len(t, got.Rows, 2)
	assert.Equal(t, "gpt-4.1", got.Rows[0].Model)
	assert.Equal(t, "gpt-4o-mini", got.Rows[1].Model)
	// Of two keys that trim to one model, the first in key order is kept: the repeat is skipped.
	provider, _, _, _ := rowOf(t, got, "gpt-4.1")
	assert.Equal(t, strPtr("azure"), provider)
}

func TestSanitizePricing_RefusesTheWholeFile(t *testing.T) {
	entries := make([]string, 0, pricingMaxModels+1)
	for i := 0; i <= pricingMaxModels; i++ {
		entries = append(entries, fmt.Sprintf(`"model-%d": {}`, i))
	}
	tooMany := "{" + strings.Join(entries, ",") + "}"

	// The messages are the ones the amp-2.x control plane answers a gateway with.
	tests := map[string]struct{ body, message string }{
		"not JSON":              {"{", "The price file must be a JSON object of models."},
		"an array":              {`[{"gpt-4.1": {}}]`, "The price file must be a JSON object of models."},
		"null":                  {"null", "The price file must be a JSON object of models."},
		"a string":              {`"gpt-4.1"`, "The price file must be a JSON object of models."},
		"no models":             {"{}", "The price file lists no models."},
		"no usable model":       {`{"sample_spec": "docs", "": {}, "o3": 5}`, "The price file has no usable model."},
		"more than 5000 models": {tooMany, "The price file lists 5001 models; at most 5000."},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := SanitizePricing([]byte(tt.body))
			assert.Nil(t, got)
			assert.ErrorIs(t, err, utils.ErrInvalidPricing)
			assert.EqualError(t, err, tt.message)
		})
	}
}
