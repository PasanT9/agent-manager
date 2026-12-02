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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
)

// An agent's proxy is per environment, so it names its project, agent and environment.
func TestAgentProxyAnnotations(t *testing.T) {
	assert.Equal(t, map[string]string{
		models.AnnotationProjectID:     "online-shop",
		models.AnnotationAgentID:       "returns-bot",
		models.AnnotationEnvironmentID: "production",
	}, agentProxyAnnotations("online-shop", "returns-bot", "production"))

	// Project and agent go together; the environment stands alone.
	assert.Equal(t, map[string]string{models.AnnotationEnvironmentID: "production"}, agentProxyAnnotations("", "returns-bot", "production"))
	assert.Nil(t, agentProxyAnnotations("", "", ""))
}

// A proxy's annotations reach its gateway deployment; one without any renders none.
func TestRenderLLMProxyCarriesAnnotations(t *testing.T) {
	provider := &models.LLMProvider{Artifact: &models.Artifact{Handle: "openai-prod"}}
	proxy := &models.LLMProxy{Handle: "returns-bot-proxy", Configuration: models.LLMProxyConfig{Name: "returns-bot-proxy", Version: "v1.0"}}

	out, err := renderLLMProxy(proxy, provider, agentProxyAnnotations("online-shop", "returns-bot", "production"))
	require.NoError(t, err)
	assert.Contains(t, out, models.AnnotationProjectID+": online-shop")
	assert.Contains(t, out, models.AnnotationAgentID+": returns-bot")
	assert.Contains(t, out, models.AnnotationEnvironmentID+": production")

	out, err = renderLLMProxy(proxy, provider, nil)
	require.NoError(t, err)
	assert.NotContains(t, out, "annotations")
}
