package nodepool

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/util/setup"
)

func TestNewCommand_RejectsInvalidGARRepository(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "omitted", want: "--gar-quay-repository: GAR repository must be set"},
		{name: "empty", args: []string{"--gar-quay-repository="}, want: "--gar-quay-repository: GAR repository must be set"},
		{
			name: "registry URL",
			args: []string{"--gar-quay-repository=us-central1-docker.pkg.dev/test-region-project/test-quay"},
			want: "--gar-quay-repository: GAR repository must be projects/PROJECT/locations/LOCATION/repositories/REPOSITORY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// If validation falls through to setup, logger creation fails before
			// the command can contact any external dependencies.
			cmd := NewCommand(&setup.RootFlags{LogFormat: "invalid"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			require.ErrorContains(t, cmd.ExecuteContext(t.Context()), tc.want)
		})
	}
}
