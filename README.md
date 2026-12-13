# kubermp: Kubernetes Rendered Manifests Pattern

> [!IMPORTANT]
> kubermp is archived and no longer developed. A plain bash script plus
> [kubenorm](https://github.com/guettli/kubenorm) does the same with less
> to learn: every `helm template` call is visible, and special cases are a
> few lines of bash instead of a config option. Start from
> [examples/rmp/render.sh](https://github.com/guettli/kubenorm/blob/main/examples/rmp/render.sh)
> and the section
> [Rendered Manifests Pattern](https://github.com/guettli/kubenorm#rendered-manifests-pattern)
> of the kubenorm README.

kubermp renders Helm charts, kustomizations, static YAML and the output of
your own scripts into plain YAML files, one file per resource. You commit
the result, and your GitOps tool (Flux, Argo CD, ...) applies exactly these
files. This is the
[Rendered Manifests Pattern](https://akuity.io/blog/the-rendered-manifests-pattern),
described by Akuity, founded by the creators of Argo.

kubermp calls `helm template` and `kustomize build`, and normalizes the
result with [kubenorm](https://github.com/guettli/kubenorm).

## Benefits

- Every change to a cluster shows up in the pull request, including the
  effect of a chart upgrade or a values change.
- The diff contains only real changes: kubenorm removes defaults, Helm
  labels and other noise, and sorts the keys.
- Nothing is templated at deploy time. Argo CD or Flux applies the plain
  files you reviewed in the pull request, so a sync brings no surprises.
- One config for several clusters, which share components or have their own.
- Static YAML and scripts are components, just like charts.
- Charts that check `.Capabilities.APIVersions` see the CRDs of the other
  components, without access to a cluster.
- Components render in parallel, and every chart version is downloaded once.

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
# yaml-language-server: $schema=https://raw.githubusercontent.com/guettli/kubermp/main/kubermp.schema.json
outDir: zz_rendered # the default

components:
  cert-manager:
    namespace: cert-manager
    helm:
      repo: https://charts.jetstack.io
      chart: cert-manager
      version: v1.21.3
      values: [values/cert-manager.yaml]

  # Static YAML: files and directories (recursive). $(cluster) is the
  # name of the cluster.
  base:
    manifests: [k8s/base, k8s/$(cluster)]

  # Any command that writes YAML to stdout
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
      monitoring:
        kustomize: k8s/monitoring

  staging:
    kubeVersion: "1.34.0"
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
    monitoring/
  staging/
    ...
```

Point the GitOps tool of each cluster to its directory, for example a Flux
Kustomization with `path: ./zz_rendered/prod`. kubermp writes no
`kustomization.yaml`; Flux generates one for a directory without it.

With `prune: true`, Flux deletes a CRD that is removed from git, and
Kubernetes deletes all its custom resources. To keep CRDs in the cluster,
annotate them in a [kubenorm config](https://github.com/guettli/kubenorm#config)
file and list it in `kubermp.yaml` with `kubenorm: {config: [kubenorm.yaml]}`:

```yaml
# kubenorm.yaml
setMetadata:
  - kind: CustomResourceDefinition
    annotations:
      kustomize.toolkit.fluxcd.io/prune: disabled
```

## Config

The first line of the example lets editors that use the YAML language
server (VS Code with the Red Hat YAML extension, Neovim, Helix, ...)
complete and check `kubermp.yaml` with
[kubermp.schema.json](kubermp.schema.json).

Top level and clusters:

| Field | Meaning |
|---|---|
| `outDir` | Output directory, default `zz_rendered` |
| `allowSecrets` | Allow components to render `Secret`s (see [Checks](#checks)) |
| `kubenorm.config` | [kubenorm config files](https://github.com/guettli/kubenorm#config) with your own rules, e.g. to skip resources, set annotations, or declare kinds of a CRD that no component renders as cluster-scoped (`clusterScopedResources`) |
| `kubenorm.skipOwned` | Drop resources with an ownerReference and resources that Kubernetes creates itself |
| `components` | Top-level components, used by the clusters that list them |
| `clusters.NAME.kubeVersion` | `helm template --kube-version`. Set it: without it, helm uses its built-in default, which changes with the helm version |
| `clusters.NAME.apiVersions` | Added to `--api-versions`, for APIs that no rendered CRD provides |

A component has one or more sources. Their output is concatenated, changed
by `postRender` and `postRenderKustomize`, and normalized into the directory
of the component:

| Field | Meaning |
|---|---|
| `namespace` | `helm template --namespace`, and set on namespaced resources without namespace |
| `helm.repo` | URL of a chart repository or `oci://registry/path`. Empty: `helm.chart` is a local path |
| `helm.chart` | Chart name, or a local path if `helm.repo` is empty |
| `helm.version` | Exact chart version; required with `helm.repo`, not allowed without |
| `helm.release` | Release name, default: the name of the component |
| `helm.values` | Values files |
| `helm.optionalValues` | Values files that are skipped if they do not exist, e.g. `values/$(cluster)/app.yaml`. Passed after `helm.values` |
| `helm.args` | More arguments for `helm template`, e.g. `[--include-crds]`. kubermp passes `--skip-tests` |
| `kustomize` | Directory for `kustomize build` |
| `manifests` | Static YAML files and directories (recursive, `*.yaml`, `*.yml`) |
| `command` | Command that writes YAML to stdout |
| `postRender` | Command that reads the YAML on stdin and writes the changed YAML to stdout |
| `postRenderKustomize` | A kustomization file without `resources`, e.g. with `patches`. kubermp adds the YAML as its resource and runs `kustomize build` in a copy of the file's directory: put the file in its own directory; it cannot reference files outside it |
| `extends` | Name of a top-level component that this component extends |

A component of a cluster extends the top-level component of the same name,
or the one named by `extends`: `helm.values`, `helm.optionalValues` and
`helm.args` are appended, other fields replace the top-level value, and a
source of another type is added. With `extends`, one chart can be used
several times in a cluster, for example with another `helm.release`.
`kubermp config` prints the components of each cluster after merging.

Paths are relative to the config file, and commands run in its directory.
`$(cluster)` in a path, argument, `namespace` or `helm.release` is replaced
by the name of the cluster.
Commands get the environment variables `KUBERMP_CLUSTER`,
`KUBERMP_COMPONENT`, `KUBERMP_NAMESPACE`, `KUBERMP_KUBE_VERSION`,
`KUBERMP_API_VERSIONS` (see [CRDs](#crds)) and `KUBERMP_CACHE_DIR`.

kubenorm drops some resources, for example Pods and Events; `-v` prints
them.

## Checks

`render` fails, and writes nothing, if

- two components render the same resource,
- a component renders no resources: an empty directory would make the
  GitOps tool delete what it applied before,
- a component renders a `Secret`, unless `allowSecrets: true` is set,
- a component renders a SOPS-encrypted file: normalizing it would break it.

## What render replaces and removes

`render` replaces the directory of every component it renders, and removes
the directories of components and clusters that are no longer in the
config. With `--cluster`, other clusters are left alone.

Every file that kubermp writes starts with `# Rendered by kubermp`. kubermp
refuses to replace or remove a directory with a file it did not write. Your
own files can live in other directories below `outDir`, for example
`zz_rendered/prod/flux-system/`. Before the first render, delete the output
of an earlier tool. Use one config per `outDir`: a render removes the
clusters that its config does not list.

## CRDs

`helm template` does not talk to a cluster. A chart that checks
`.Capabilities.APIVersions`, for example to render a `ServiceMonitor` only if
the CRD exists, would silently leave out resources. kubermp passes the API
versions of the CRDs that the other components of the cluster render to
`--api-versions`, and to commands as `KUBERMP_API_VERSIONS`: comma-separated
`group/version` and `group/version/Kind`. The CRDs of a component itself are
not passed to it, so a chart that renders its CRDs only if they are missing
gives a stable result. CRDs in the `crds/` directory of a chart are rendered
only with `helm.args: [--include-crds]`.

The API versions come from the last render in the output directory. If the
CRDs change, the helm components and commands that see other API versions
are rendered again, in a second round. After 5 rounds without stable API
versions, `render` fails. kubenorm also uses the CRDs of the cluster to
remove their schema defaults from custom resources.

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
      - run: kubermp render --diff # --check, and print the diff
```

Charts are cached in `$KUBERMP_CACHE_DIR`, default `kubermp` in the user
cache directory (`~/.cache/kubermp` on Linux). Cache it in CI to save the
downloads.

helm pulls `oci://` charts with the registry credentials of
`~/.docker/config.json`. If you use only public charts and stale
credentials make pulls fail, set `DOCKER_CONFIG` to an empty directory.

## Renovate

Let [Renovate](https://docs.renovatebot.com) update the chart versions in
`kubermp.yaml`:

```json
{
  "extends": ["github>guettli/kubermp"]
}
```

Renovate updates `helm.version` where `helm.repo`, `helm.chart` and
`helm.version` are in the same entry, in files named `kubermp.yaml` or
`kubermp.yml`.

The rendered files must change with the version. This workflow renders in
every Renovate branch and commits the result:

```yaml
# .github/workflows/renovate-render.yml
name: renovate-render
on:
  push:
    branches: ["renovate/**"]
permissions:
  contents: read # the push uses RENDER_TOKEN
concurrency:
  group: ${{ github.ref }}
  cancel-in-progress: true
jobs:
  render:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
        with:
          token: ${{ secrets.RENDER_TOKEN }} # see below
      - uses: jdx/mise-action@v5 # installs kubermp, helm and kustomize of mise.toml
      - run: kubermp render
      - run: |
          git config user.name kubermp-render
          git config user.email kubermp-render@invalid
          git add -A
          git diff --cached --quiet || { git commit -m "kubermp render"; git push; }
```

A push with the default `GITHUB_TOKEN` starts no workflow runs, so CI would
not check the rendered commit. `RENDER_TOKEN` is a fine-grained personal
access token with "Contents: read and write" (or create a GitHub App token
in the job with `actions/create-github-app-token`). Add
`"gitIgnoredAuthors": ["kubermp-render@invalid"]` to the Renovate config, so
Renovate keeps updating the branch. If Renovate merges automatically, make
the CI job with `kubermp render --check` a required check, so it does not
merge before the render commit.

## Usage

`kubermp config [-c FILE] [--cluster X]` prints the config with the
components of each cluster after merging, see [Config](#config).

Exit codes: 0 ok, 1 `render --check` or `--diff` found differences, 2 error.

<!-- usage:start -->
```text
Render all components of all clusters (or of --cluster) and write each
component to OUTDIR/CLUSTER/COMPONENT/, replacing the last render.
Directories of components and clusters that are no longer in the config are
removed; with --cluster, other clusters are left alone. With --component,
only these components are rendered (not the ones that extend them) and
nothing is removed; the other components keep their last render, and their
CRDs are read from it. kubermp refuses to
replace or remove a directory with a file it did not write.

With --check nothing is written: kubermp lists on stderr the files that
differ and exits 1 if the output directory is not up to date. Use it in CI.
--diff also prints a unified diff to stdout, with paths relative to the
output directory (patch -p1 -d OUTDIR).

Usage:
  kubermp render [flags]

Flags:
      --cache-dir string    Chart cache (default $KUBERMP_CACHE_DIR or the user cache directory)
      --check               Do not write; exit 1 if the output directory is not up to date
      --cluster strings     Render only these clusters (comma-separated)
      --component strings   Render only these components (comma-separated); the others keep their last render
  -c, --config string       Config file (default "kubermp.yaml")
      --diff                Like --check, and print a unified diff of the differences to stdout
  -h, --help                help for render
  -j, --jobs int            Components rendered in parallel (0: number of CPUs)
  -v, --verbose             Print every rendered component with its duration and round, the resources kubenorm drops, and missing optional values files
```
<!-- usage:end -->

## Development

```terminal
mise install    # go, helm, kustomize, golangci-lint, prek, ...
prek install    # git hook: tests, lint, README usage block
go test ./...   # go test ./... -update rewrites testdata/golden
```

## Related

- [kubenorm](https://github.com/guettli/kubenorm) Normalize Kubernetes YAML files on disk. kubermp uses it.
- [dumpall](https://github.com/guettli/dumpall) Dump all resources of a cluster as normalized YAML, to compare the cluster with the rendered files.
- [konmon](https://github.com/guettli/konmon) Kubernetes Condition Monitor: watch all resources, keep a history in SQLite, alert via Alertmanager.
- [wol](https://github.com/guettli/wol) Working out Loud: notes of the author.
