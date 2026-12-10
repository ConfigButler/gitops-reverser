// SPDX-License-Identifier: Apache-2.0

package manifestanalyzer

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file is read up to its limit and no further, also when it holds more than its size said: one that
// is still being written.
func TestReadWithin_StopsAtTheLimit(t *testing.T) {
	content, err := ReadWithin(strings.NewReader("12345"), 5, 5)
	require.NoError(t, err)
	assert.Equal(t, "12345", string(content))
	_, err = ReadWithin(strings.NewReader(""), 6, 5)
	assert.True(t, IsFileTooLarge(err), "by its size")
	_, err = ReadWithin(strings.NewReader("123456"), 5, 5)
	assert.True(t, IsFileTooLarge(err), "by what it holds")
}

// A chart's template that is too large to read is reported, and never counted as one that renders as
// written. The packaged subchart beside it is listed without being read.
func TestScanCharts_ATemplateTooLargeIsNotStatic(t *testing.T) {
	scan := CollectFolder(fstest.MapFS{
		"chart/Chart.yaml":           {Data: []byte("apiVersion: v2\nname: web\nversion: 1.0.0\n")},
		"chart/templates/big.txt":    {Data: []byte("{{ x }}" + strings.Repeat("x", MaxInputBytes))},
		"chart/templates/plain.yaml": {Data: []byte("kind: ConfigMap\n")},
		"chart/charts/sub.tgz":       {Data: make([]byte, MaxInputBytes+1)},
	}, nil)
	require.Len(t, scan.Charts, 1)
	templated := map[string]bool{}
	for _, f := range scan.Charts[0].Files {
		templated[f.Path] = f.Templated
	}
	assert.Equal(t, map[string]bool{"chart/Chart.yaml": false, "chart/templates/big.txt": true,
		"chart/templates/plain.yaml": false, "chart/charts/sub.tgz": false}, templated)
	require.Len(t, scan.Charts[0].Problems, 1)
	assert.Contains(t, scan.Charts[0].Problems[0], "chart/templates/big.txt: the file is 1.1 MiB")
}
