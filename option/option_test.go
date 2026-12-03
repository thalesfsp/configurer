package option_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/thalesfsp/configurer/option"
)

func TestKeyCaser(t *testing.T) {
	const key = "databaseReadURL"

	for _, test := range []struct {
		format string
		want   string
	}{
		{option.Snake, "database_read_url"},
		{option.Camel, "DatabaseReadUrl"},
		{option.Kebab, "database-read-url"},
		{option.Lower, "databasereadurl"},
		{option.Upper, "DATABASEREADURL"},
		{"unrecognized", key},
	} {
		t.Run(test.format, func(t *testing.T) {
			require.Equal(t, test.want, option.WithKeyCaser(test.format)(key))
		})
	}
}

func TestWriteOptionsRejectEmptyValuesWithoutChangingDestination(t *testing.T) {
	for _, test := range []struct {
		name string
		set  func(string) option.WriteFunc
	}{
		{"target", option.WithTarget},
		{"environment", option.WithEnvironment},
		{"HTTP verb", option.WithHTTPVerb},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := option.Write{Target: "actions", Environment: "production", HTTPVerb: http.MethodPut}
			got := original

			require.Error(t, test.set("")(&got))
			require.Equal(t, original, got)
		})
	}
}
