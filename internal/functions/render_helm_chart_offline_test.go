package functions

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kyaml "sigs.k8s.io/kustomize/kyaml/yaml"
)

func chartFiles(version string, extra map[string]string) map[string]string {
	files := map[string]string{
		"Chart.yaml": fmt.Sprintf("apiVersion: v2\nname: test-chart\nversion: %s\n", version),
	}
	for name, body := range extra {
		files[name] = body
	}
	return files
}

func writeChartDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return dir
}

func writeChartArchive(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: "test-chart/" + name, Mode: 0o600, Size: int64(len(body)),
		}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	require.NoError(t, f.Close())
}

// nodeData returns the string at the given path of the only rendered node.
func nodeData(t *testing.T, nodes []*kyaml.RNode, path ...string) string {
	t.Helper()
	require.Len(t, nodes, 1)
	value, err := nodes[0].Pipe(kyaml.Lookup(path...))
	require.NoError(t, err)
	require.NotNil(t, value)
	return value.YNode().Value
}

const capabilitiesTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  kube: {{ .Capabilities.KubeVersion.Version | quote }}
  api: {{ .Capabilities.APIVersions.Has "example.com/v1" | quote }}
  lookup: {{ lookup "v1" "Namespace" "" "default" | toJson | quote }}
`

func TestRenderHelmChartCapabilities(t *testing.T) {
	fn := RenderHelmChartFunction{
		ReleaseName: "test",
		Chart:       writeChartDir(t, chartFiles("0.1.0", map[string]string{"templates/cm.yaml": capabilitiesTemplate})),
		KubeVersion: "v1.29.0",
		APIVersions: []string{"example.com/v1"},
	}

	nodes, err := fn.Filter(nil)
	require.NoError(t, err)
	assert.Equal(t, "v1.29.0", nodeData(t, nodes, "data", "kube"))
	assert.Equal(t, "true", nodeData(t, nodes, "data", "api"))
	assert.Equal(t, "{}", nodeData(t, nodes, "data", "lookup"))

	fn.KubeVersion = "garbage"
	_, err = fn.Filter(nil)
	assert.ErrorContains(t, err, "unable to parse kubeVersion")
}

func TestRenderHelmChartNullValueRemovesDefault(t *testing.T) {
	fn := RenderHelmChartFunction{
		ReleaseName: "test",
		Chart: writeChartDir(t, chartFiles("0.1.0", map[string]string{
			"values.yaml":       "limits:\n  cpu: 1\n  memory: 2\n",
			"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  limits: {{ .Values.limits | toJson | quote }}\n",
		})),
		Values: map[string]interface{}{"limits": map[string]interface{}{"cpu": nil}},
	}

	nodes, err := fn.Filter(nil)
	require.NoError(t, err)
	assert.Equal(t, `{"memory":2}`, nodeData(t, nodes, "data", "limits"))
}

func TestRenderHelmChartRepoVersion(t *testing.T) {
	repoDir := t.TempDir()
	index := "apiVersion: v1\nentries:\n  test-chart:\n"
	for _, version := range []string{"0.2.0", "0.1.0"} {
		archive := fmt.Sprintf("test-chart-%s.tgz", version)
		writeChartArchive(t, filepath.Join(repoDir, archive), chartFiles(version, map[string]string{
			"templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\ndata:\n  version: {{ .Chart.Version | quote }}\n",
		}))
		index += fmt.Sprintf("  - apiVersion: v2\n    name: test-chart\n    version: %s\n    urls: [%s]\n", version, archive)
	}
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "index.yaml"), []byte(index), 0o600))
	server := httptest.NewServer(http.FileServer(http.Dir(repoDir)))
	t.Cleanup(server.Close)

	for requested, rendered := range map[string]string{"0.1.0": "0.1.0", "": "0.2.0"} {
		fn := RenderHelmChartFunction{Repo: server.URL, Chart: "test-chart", Version: requested}
		nodes, err := fn.Filter(nil)
		require.NoError(t, err)
		assert.Equal(t, rendered, nodeData(t, nodes, "data", "version"))
	}

	fn := RenderHelmChartFunction{Repo: server.URL, Chart: "test-chart", Version: "9.9.9"}
	_, err := fn.Filter(nil)
	assert.ErrorContains(t, err, "unable to resolve chart url")
}

func TestRenderHelmChartKeepsFinalNewline(t *testing.T) {
	configMap := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\n%sdata:\n  script: |\n    echo hello\n"
	crd := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: tests.example.com\nspec:\n  description: |\n    echo hello\n"

	tests := []struct {
		name, file, body string
		path             []string
	}{
		{"template", "templates/cm.yaml", fmt.Sprintf(configMap, ""), []string{"data", "script"}},
		{"hook", "templates/hook.yaml", fmt.Sprintf(configMap, "  annotations:\n    helm.sh/hook: pre-install\n"), []string{"data", "script"}},
		{"crd", "crds/crd.yaml", crd, []string{"spec", "description"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fn := RenderHelmChartFunction{
				ReleaseName: "test",
				Chart:       writeChartDir(t, chartFiles("0.1.0", map[string]string{test.file: test.body})),
			}
			nodes, err := fn.Filter(nil)
			require.NoError(t, err)
			assert.Equal(t, "echo hello\n", nodeData(t, nodes, test.path...))
		})
	}
}

func TestRenderHelmChartNormalizesKubeVersion(t *testing.T) {
	template := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  version: {{ .Capabilities.KubeVersion.Version | quote }}
  gitVersion: {{ .Capabilities.KubeVersion.GitVersion | quote }}
  atLeast128: {{ semverCompare ">=1.28-0" .Capabilities.KubeVersion.Version | quote }}
  atLeast128Strict: {{ semverCompare ">=1.28.0" .Capabilities.KubeVersion.Version | quote }}
`
	for kubeVersion, normalized := range map[string]string{
		"v1.28+":          "v1.28",
		"v1.29.0-gke.123": "v1.29.0",
		"1.30.2+k3s1":     "v1.30.2",
	} {
		t.Run(kubeVersion, func(t *testing.T) {
			fn := RenderHelmChartFunction{
				ReleaseName: "test",
				Chart:       writeChartDir(t, chartFiles("0.1.0", map[string]string{"templates/cm.yaml": template})),
				KubeVersion: kubeVersion,
			}
			nodes, err := fn.Filter(nil)
			require.NoError(t, err)
			assert.Equal(t, normalized, nodeData(t, nodes, "data", "version"))
			assert.Equal(t, normalized, nodeData(t, nodes, "data", "gitVersion"))
			assert.Equal(t, "true", nodeData(t, nodes, "data", "atLeast128"))
			assert.Equal(t, "true", nodeData(t, nodes, "data", "atLeast128Strict"))
		})
	}
}

func TestRenderHelmChartKeepsHookPayload(t *testing.T) {
	header := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\n  annotations:\n    helm.sh/hook: pre-install\ndata:\n"

	for name, body := range map[string]string{
		"keep all newlines": "  script: |+\n    echo hello\n",
		"no newline at end": "  script: |\n    echo hello",
	} {
		t.Run(name, func(t *testing.T) {
			fn := RenderHelmChartFunction{
				ReleaseName: "test",
				Chart:       writeChartDir(t, chartFiles("0.1.0", map[string]string{"templates/hook.yaml": header + body})),
			}
			nodes, err := fn.Filter(nil)
			require.NoError(t, err)
			assert.Equal(t, "echo hello\n", nodeData(t, nodes, "data", "script"))
		})
	}
}

func TestRenderHelmChartMergeKeys(t *testing.T) {
	merge := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
  labels: &labels
    app: test
  annotations:
    <<: *labels
    extra: test
`
	literal := `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  {{- toYamlPretty .Values.data | nindent 2 }}
`

	tests := []struct {
		name, template, expected string
		values                   map[string]interface{}
	}{
		{
			name:     "merge key",
			template: merge,
			expected: "# Source: test-chart/templates/cm.yaml\n" + merge,
		},
		{
			name:     "literal key",
			template: literal,
			values:   map[string]interface{}{"data": map[string]interface{}{"<<": "literal"}},
			expected: `# Source: test-chart/templates/cm.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: test
data:
  "<<": literal
`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fn := RenderHelmChartFunction{
				ReleaseName: "test",
				Chart:       writeChartDir(t, chartFiles("0.1.0", map[string]string{"templates/cm.yaml": test.template})),
				Values:      test.values,
			}
			nodes, err := fn.Filter(nil)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			rendered, err := nodes[0].String()
			require.NoError(t, err)
			assert.Equal(t, test.expected, rendered)
		})
	}
}
