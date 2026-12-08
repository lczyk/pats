package eval

import (
	"testing"

	"github.com/lczyk/assert/require"

	"github.com/lczyk/pats/internal/machine"
)

func hd(name string) *machine.Harness { return machine.Defaults().Harness(name) }

func harnessNames() []string { return machine.Defaults().Names() }

func tables(t *testing.T, src string) *machine.Tables {
	t.Helper()
	tb, err := machine.Parse([]byte(src))
	require.NoError(t, err)
	return tb
}
