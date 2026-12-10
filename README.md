# kubermp: Kubernetes Rendered Manifests Pattern

kubermp renders Helm charts, kustomizations, static YAML and the output of
your own scripts into plain YAML files, one file per resource. You commit
the result, and your GitOps tool (Flux, Argo CD, ...) applies exactly these
files. This is the
[Rendered Manifests Pattern](https://akuity.io/blog/the-rendered-manifests-pattern),
described by Akuity, the creators of Argo.

kubermp uses [kubenorm](https://github.com/guettli/kubenorm) to normalize
the output, `helm` to render charts and `kustomize` to build
kustomizations.

## Benefits

- Every change to a cluster is visible in the pull request: a chart upgrade
  that adds a Deployment, a values change that drops a NetworkPolicy, a new
  default of a chart.
- The diff shows only real changes: kubenorm removes defaults, Helm labels
  and other noise, and sorts the keys.
- Nothing is templated at deploy time. The GitOps tool applies plain files.
- Several clusters in one config. Clusters share components and add their
  own values, or have completely different components.
- Static YAML and custom scripts are components like charts, for everything
  that is neither a chart nor a kustomization.
- Charts see the CRDs of the cluster in `.Capabilities.APIVersions`, without
  access to the cluster (see [CRDs](#crds)).
- Components render in parallel, and every chart version is downloaded only
  once.
- Deleted resources disappear from the output, so the pull request shows
  the deletion.
- A resource that two components render fails the render, instead of two
  components fighting over it in the cluster.
- `kubermp render --check` in CI fails if the committed files are not up to
  date.

## Install

With [mise](https://mise.jdx.dev), together with helm and kustomize:

```terminal
mise use --pin github:guettli/kubermp@latest helm@latest kustomize@latest
```

Or download a binary from the
[releases](https://github.com/guettli/kubermp/releases).

## Example

`kubermp.yaml`:

```yaml
outDir: zz_rendered # the default

components:
  cert-manager:
    namespace: cert-manager
    helm:
      repo: https://charts.jetstack.io
      chart: cert-manager
      version: v1.21.3
      values: [values/cert-manager.yaml]

  # Static YAML: files and directories (recursive)
  base:
    manifests: [k8s/base]

  # Any script that writes YAML to stdout
  generated:
    command: [./scripts/generate.sh]

clusters:
  prod:
    kubeVersion: "1.34.0"
    components:
      cert-manager:
        helm:
          values: [values/prod/cert-manager.yaml] # added to the values above
      base: {}
      generated: {}
      # A component of this cluster only
      prod-extras:
        kustomize: k8s/prod-extras

  staging:
    components:
      cert-manager: {}
      base: {}
```

`kubermp render` writes one directory per cluster and component:

```text
zz_rendered/
  prod/
    cert-manager/
      cert-manager/apps_Deployment/cert-manager.yaml
      _cluster/apiextensions.k8s.io_CustomResourceDefinition/certificates.cert-manager.io.yaml
      ...
    base/
    generated/
    prod-extras/
  staging/
    ...
```

Point the GitOps tool of each cluster to its directory, for example a Flux
Kustomization with `path: ./zz_rendered/prod`.

## Config

A component has one or more sources. Their output is concatenated, piped
through `postRender` and normalized into the directory of the component.

| Field | Meaning |
|---|---|
| `namespace` | `helm template --namespace`, and set on namespaced resources without namespace |
| `helm.repo` | URL of a chart repository or `oci://registry/path`. Empty: `helm.chart` is a local path |
| `helm.chart`, `helm.version` | Chart name and version. The version is required for a repository |
| `helm.release` | Release name, default: the name of the component |
| `helm.values` | Values files |
| `helm.args` | More arguments for `helm template`, e.g. `[--include-crds]` |
| `kustomize` | Directory for `kustomize build` |
| `manifests` | Static YAML files and directories (recursive, `*.yaml`, `*.yml`) |
| `command` | Command that writes YAML to stdout |
| `postRender` | Command that reads the YAML on stdin and writes the changed YAML to stdout |

A component in a cluster with the name of a top-level component extends
it: `helm.values` and `helm.args` are appended, other fields replace the
top-level value. A cluster can also define a component of its own.

Per cluster, `kubeVersion` is passed to `helm template --kube-version`, and
`apiVersions` are added to `--api-versions`, for APIs that no rendered CRD
provides.

Paths are relative to the config file, and commands run in its directory.
Commands get the environment variables `KUBERMP_CLUSTER`,
`KUBERMP_COMPONENT`, `KUBERMP_NAMESPACE`, `KUBERMP_KUBE_VERSION` and
`KUBERMP_API_VERSIONS`.

`kubenorm.config` lists [kubenorm config files](https://github.com/guettli/kubenorm#config)
with your own rules, for example to skip resources or to set annotations.
`kubenorm.skipOwned: true` drops resources with an ownerReference.

## CRDs

`helm template` does not talk to a cluster. A chart that checks
`.Capabilities.APIVersions`, for example to render a `ServiceMonitor` only if
the CRD exists, would silently leave out resources. kubermp passes the API
versions of all CRDs that the other components of the cluster render to
`--api-versions`. The CRDs of a component itself are not passed to it, so a
chart that renders its CRDs only if they are missing gives a stable result.

The API versions come from the last render in the output directory. If the
CRDs change, the affected charts are rendered again with the new API
versions. kubenorm also uses the CRDs of the cluster to remove their schema
defaults from custom resources.

## Check in CI

```yaml
# .github/workflows/rendered.yml
name: rendered
on: pull_request
jobs:
  rendered:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: jdx/mise-action@v5 # installs kubermp, helm and kustomize of mise.toml
      - run: kubermp render --check
```

Charts are cached in `$KUBERMP_CACHE_DIR`, default `kubermp` in the user
cache directory (`~/.cache/kubermp` on Linux). Cache it in CI to save the
downloads.

## Renovate

Let [Renovate](https://docs.renovatebot.com) update the chart versions in
`kubermp.yaml`:

```json
{
  "extends": ["github>guettli/kubermp"]
}
```

Renovate updates `helm.version` where `helm.repo` and `helm.chart` are set
in the same entry. Re-render in the Renovate branch, for example with a CI
job that runs `kubermp render` and commits the result.

## Usage

<!-- usage:start -->
```text
Render all components of all clusters (or of --cluster) and write each
component to OUTDIR/CLUSTER/COMPONENT/, replacing the last render.
Directories of components and clusters that are no longer in the config are
removed.

With --check nothing is written: kubermp lists the files that differ and
exits 1 if the output directory is not up to date. Use it in CI.

Usage:
  kubermp render [flags]

Flags:
      --cache-dir string   Chart cache (default $KUBERMP_CACHE_DIR or the user cache directory)
      --check              Do not write; exit 1 if the output directory is not up to date
      --cluster strings    Render only these clusters (comma-separated)
  -c, --config string      Config file (default "kubermp.yaml")
  -h, --help               help for render
  -j, --jobs int           Components rendered in parallel (0: number of CPUs)
  -v, --verbose            Print every rendered component with its duration and round
```
<!-- usage:end -->

## Development

```terminal
mise install    # go, helm, kustomize, golangci-lint, prek, ...
prek install    # git hook: tests, lint, README usage block
go test ./...   # go test ./... -update rewrites testdata/golden
```
