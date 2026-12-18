//go:build !persona_core_only && !persona_without_github

package connector_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/connector/conformance"
	"github.com/nwverse/persona/server/internal/connector/conformance/githubtest"
	_ "github.com/nwverse/persona/server/internal/modules/all"
)

func init() { githubtest.RunChild() }

// GitHub is one implementation of the connector protocol: what it gives directly, it gives through the wire.
func TestGitHubConformance(t *testing.T) {
	api, _ := githubtest.RepositoryServer(t, githubtest.Yesterday())
	c := githubtest.Open(t, api)
	conformance.Check(t, c)
}
