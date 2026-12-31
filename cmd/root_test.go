package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/cli-runtime/pkg/genericiooptions"
)

func TestPluginUsage(t *testing.T) {
	const help = "--help"

	for _, tc := range []struct {
		args  []string
		usage string
	}{
		{[]string{help}, "kubectl syncpod [command]"},
		{[]string{"download", help}, "kubectl syncpod download [flags]"},
		{[]string{"upload", help}, "kubectl syncpod upload [flags]"},
		{[]string{"download-sts", help}, "kubectl syncpod download-sts <statefulset> [flags]"},
		{[]string{"upload-sts", help}, "kubectl syncpod upload-sts <statefulset> [flags]"},
		{[]string{"help", "download"}, "kubectl syncpod download [flags]"},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			streams, _, out, _ := genericiooptions.NewTestIOStreams()
			root := NewRootCmd(t.Context(), streams)
			root.SetArgs(tc.args)
			require.NoError(t, root.Execute())
			require.Contains(t, out.String(), "Usage:\n  "+tc.usage)
		})
	}
}
