package server_test

import (
	"os"
	"testing"

	"github.com/carlosFattor/AgentAISupport/internal/testkit"
)

func TestMain(m *testing.M) { os.Exit(testkit.Run(m)) }

// newDatabase creates an empty database for one test.
func newDatabase(t *testing.T) string { return testkit.NewDatabase(t) }

func dropDatabase(name string) { testkit.DropDatabase(name) }
