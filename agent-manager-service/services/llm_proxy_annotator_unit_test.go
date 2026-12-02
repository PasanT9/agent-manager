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
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/clients/clientmocks"
	"github.com/wso2/agent-manager/agent-manager-service/models"
)

// annotatorFixture names one project and one environment, and gives a proxy no owner unless one is set.
func annotatorFixture(owner *proxyOwner) (*proxyAnnotator, uuid.UUID, uuid.UUID) {
	projectUUID, envUUID := uuid.New(), uuid.New()
	oc := &clientmocks.OpenChoreoClientMock{
		ListProjectsFunc: func(context.Context, string) ([]*models.ProjectResponse, error) {
			return []*models.ProjectResponse{{UUID: projectUUID.String(), Name: "online-shop"}}, nil
		},
		ListEnvironmentsFunc: func(context.Context, string) ([]*models.EnvironmentResponse, error) {
			return []*models.EnvironmentResponse{{UUID: envUUID.String(), Name: "production"}}, nil
		},
	}
	return &proxyAnnotator{
		oc:    oc,
		owner: func(context.Context, uuid.UUID) (*proxyOwner, error) { return owner, nil },
	}, projectUUID, envUUID
}

// A proxy created before proxies were stamped carries nothing; rendering names its project.
func TestProxyAnnotator_StampsAnOldProxyWithItsProject(t *testing.T) {
	a, projectUUID, _ := annotatorFixture(nil)
	proxy := &models.LLMProxy{Handle: "old", ProjectUUID: projectUUID}
	got, err := a.annotations(context.Background(), "acme", proxy)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{models.AnnotationProjectID: "online-shop"}, got)
	assert.Nil(t, proxy.Configuration.Annotations, "the stored map is not changed")
}

func TestProxyAnnotator_ProjectNoLongerThereIsLeftOut(t *testing.T) {
	a, _, _ := annotatorFixture(nil)
	got, err := a.annotations(context.Background(), "acme", &models.LLMProxy{Handle: "x", ProjectUUID: uuid.New()})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestProxyAnnotator_ALookupFailureIsReturned(t *testing.T) {
	a, projectUUID, _ := annotatorFixture(nil)
	a.oc.(*clientmocks.OpenChoreoClientMock).ListProjectsFunc = func(context.Context, string) ([]*models.ProjectResponse, error) {
		return nil, errors.New("openchoreo is down")
	}
	_, err := a.annotations(context.Background(), "acme", &models.LLMProxy{Handle: "x", ProjectUUID: projectUUID})
	require.Error(t, err)
}

func TestProxyAnnotator_WhatTheProxyStoresWins(t *testing.T) {
	a, projectUUID, _ := annotatorFixture(nil)
	proxy := &models.LLMProxy{
		Handle: "x", ProjectUUID: projectUUID,
		Configuration: models.LLMProxyConfig{Annotations: map[string]string{models.AnnotationProjectID: "kept"}},
	}
	got, err := a.annotations(context.Background(), "acme", proxy)
	require.NoError(t, err)
	assert.Equal(t, "kept", got[models.AnnotationProjectID])
}

// An agent's proxy also names its agent, and the environment it serves.
func TestProxyAnnotator_AnAgentProxyGetsItsAgentAndEnvironment(t *testing.T) {
	a, projectUUID, envUUID := annotatorFixture(nil)
	a.owner = func(context.Context, uuid.UUID) (*proxyOwner, error) {
		return &proxyOwner{ProjectName: "online-shop", AgentID: "returns-bot", EnvironmentUUID: envUUID}, nil
	}
	got, err := a.annotations(context.Background(), "acme", &models.LLMProxy{Handle: "x", ProjectUUID: projectUUID})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		models.AnnotationProjectID:     "online-shop",
		models.AnnotationAgentID:       "returns-bot",
		models.AnnotationEnvironmentID: "production",
	}, got)
}
