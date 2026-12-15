package util

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thalesfsp/customerror/v2"
)

func TestCustomErrorV2Contract(t *testing.T) {
	t.Run("positive_valid_uuid_id_tag", func(t *testing.T) {
		var sample struct {
			ID string `id:"uuid"`
		}

		require.NoError(t, SetID(&sample))
		assert.NotEmpty(t, sample.ID)
	})

	t.Run("negative_invalid_id_tag_returns_customerror_v2", func(t *testing.T) {
		var sample struct {
			ID string `id:"ulid"`
		}

		err := SetID(&sample)
		require.Error(t, err)

		cErr, ok := customerror.To(err)
		require.True(t, ok, "error must be a customerror/v2 instance")
		assert.Equal(t, 400, cErr.StatusCode)
		assert.True(t, customerror.IsHTTPStatus(err, 400))
		assert.Contains(t, err.Error(), "invalid ID type")
	})

	t.Run("negative_no_customerror_v1_or_elastic_apm_linked", func(t *testing.T) {
		out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "github.com/thalesfsp/configurer/...").CombinedOutput()
		require.NoError(t, err, "go list failed: %s", out)

		for dep := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
			assert.NotEqual(t, "github.com/thalesfsp/"+"customerror", dep, "must not link customerror v1")
			assert.False(t, strings.HasPrefix(dep, "go.elastic.co/apm"), "must not link Elastic APM: %s", dep)
		}
	})
}
