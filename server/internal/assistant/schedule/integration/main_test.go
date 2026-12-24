package integration_test

import (
	"os"
	"testing"

	"github.com/nwverse/persona/server/internal/db/dbtest"
)

// TestMain gives every test the run's own database when PERSONA_TEST_DATABASE_URL names one (dbtest).
func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }
