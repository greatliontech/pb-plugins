# `pb-plugins`

`pb-plugins` is the reproducible multi-platform OCI code-generation plugin catalog behind `ghcr.io/greatliontech/pb-plugins`, packaging **73 Protocol Buffers plugins** across `78` version tags for [`pb`](https://github.com/greatliontech/pb).

Each plugin is named `<owner>/<plugin>`, publishes a single multi-platform OCI image index per version, and is signed keyless with Sigstore OIDC in GitHub Actions. No Dockerfile and no container daemon take part: `ocifs.Publish` assembles deterministic OCI layers directly in Go.

---

## Contents

- [Using `pb-plugins` in `pb.yaml`](#using-pb-plugins-in-pbyaml)
- [Platforms & Sandbox Execution](#platforms--sandbox-execution)
- [Plugin Catalog (73 Plugins)](#plugin-catalog-73-plugins)
  - [Core Protocol Buffers (`protocolbuffers/*`)](#core-protocol-buffers-protocolbuffers)
  - [Connect RPC (`connectrpc/*`)](#connect-rpc-connectrpc)
  - [gRPC (`grpc/*`)](#grpc-grpc)
  - [gRPC-Gateway & OpenAPI (`grpc-ecosystem/*`)](#grpc-gateway--openapi-grpc-ecosystem)
  - [Protobuf-ES, Protoschema & Legacy PGV/Connect (`bufbuild/*`)](#protobuf-es-protoschema--legacy-pgvconnect-bufbuild)
  - [Rust `buffa` (`anthropics/*`)](#rust-buffa-anthropics)
  - [Swift Protobuf (`apple/*`)](#swift-protobuf-apple)
  - [PluginRPC (`pluginrpc/*`)](#pluginrpc-pluginrpc)
  - [Community Generators (`community/*`)](#community-generators-community)
- [Maintainer Reference](#maintainer-reference)
  - [Repository Layout](#repository-layout)
  - [Recipe Kinds](#recipe-kinds)
  - [Build, Probe & Linking Invariants](#build-probe--linking-invariants)
  - [CI, Bump & Publish Pipelines](#ci-bump--publish-pipelines)
  - [Running `cmd/catalog` Locally](#running-cmdcatalog-locally)
- [License](#license)

---

## Using `pb-plugins` in `pb.yaml`

Reference any plugin as `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<version>` under `generate.plugins`:

```yaml title="pb.yaml"
# yaml-language-server: $schema=https://greatliontech.github.io/pb/schemas/pb.schema.json
module: github.com/acme/orders
root: proto
generate:
  clean: true
  plugins:
    - ref: ghcr.io/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12
      out: gen/go
      opt: paths=source_relative
    - ref: ghcr.io/greatliontech/pb-plugins/connectrpc/go:v1.21.0
      out: gen/go
      opt: paths=source_relative
  overrides:
    - files:
        - "**/*.proto"
      option: go_package
      cel: "'github.com/acme/orders/gen/go/' + dir(file)"
```

Pin manifest-list digests and Sigstore provenance in `pb.lock` and generate code:

```sh
pb dep tidy
pb generate
```

`pb` automatically derives the canonical `pb-plugins` keyless OIDC identity (`issuer: https://token.actions.githubusercontent.com`, `san: https://github.com/greatliontech/pb-plugins/.github/workflows/publish.yaml@refs/heads/main`) for every `ghcr.io/greatliontech/pb-plugins/*` reference. Under the default `allow-unsigned` posture, `pb dep tidy` opportunistically verifies and locks Sigstore provenance into `pb.lock`, and once verified, `pb` refuses silent downgrades to unsigned across both re-fetches and tag updates. Set `trust.posture: require-provenance` in `pb.yaml` to require verified provenance from the very first fetch with no `trust.plugins` boilerplate needed.

When migrating an existing project with `pb migrate`, all 73 catalogued `<owner>/<plugin>` remote plugin references map directly onto `ghcr.io/greatliontech/pb-plugins/<owner>/<plugin>:<tag>`.

---

## Platforms & Sandbox Execution

`pb-plugins` targets `pb`'s six platforms: **`linux/amd64`**, **`linux/arm64`**, **`darwin/amd64`**, **`darwin/arm64`**, **`windows/amd64`**, and **`windows/arm64`**.

- **Baseless / static-Linux plugins (`go`, `rust`, and `swift` kinds)**: Carry no base image (`/` holds the plugin executable alone, statically linked on Linux) and execute natively inside `pb`'s OS sandbox on every host tier, including Linux `Strong` (userns + seccomp), Linux `OS` (Landlock + seccomp, where unprivileged user namespaces are disabled), macOS Seatbelt, and Windows AppContainer + Job Object.
- **Base-layered / bundled-runtime plugins (`node`, `release`, `bazel`, `dart`, `jvm`, and `python` kinds)**: Layer Linux trees atop digest-pinned distroless `cc` (`gcr.io/distroless/cc-debian13`) and bundle self-contained runtimes where required (`jre/` for `jvm`, `node` + `app/` for `node (runtime)`, `python/` + `app/` for `python`). They run natively on macOS, Windows, and Linux `Strong` userns+seccomp hosts. On Linux `OS`-tier hosts (where chroot/pivot_root into the base rootfs is unavailable without user namespaces), `pb`'s default `auto` runner runs them inside a hardened network-isolated `docker` or `podman` container (`--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges`) when a container engine is reachable.

---

## Plugin Catalog (73 Plugins)

### Core Protocol Buffers (`protocolbuffers/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`protocolbuffers/cpp`](plugins/protocolbuffers/cpp/versions) | `v36.2` | `protoc-gen-cpp` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/csharp`](plugins/protocolbuffers/csharp/versions) | `v36.2` | `protoc-gen-csharp` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/dart`](plugins/protocolbuffers/dart/versions) | `v25.1.0` | `protoc-gen-dart` | `dart` | all 6 | [google/protobuf.dart](https://github.com/google/protobuf.dart) |
| [`protocolbuffers/go`](plugins/protocolbuffers/go/versions) | `v1.36.12` | `protoc-gen-go` | `go` | all 6 | [protocolbuffers/protobuf-go](https://github.com/protocolbuffers/protobuf-go) |
| [`protocolbuffers/java`](plugins/protocolbuffers/java/versions) | `v36.2` | `protoc-gen-java` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/js`](plugins/protocolbuffers/js/versions) | `v4.0.3` | `protoc-gen-js` | `release` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf-javascript](https://github.com/protocolbuffers/protobuf-javascript) |
| [`protocolbuffers/kotlin`](plugins/protocolbuffers/kotlin/versions) | `v36.2` | `protoc-gen-kotlin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/objc`](plugins/protocolbuffers/objc/versions) | `v36.2` | `protoc-gen-objc` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/php`](plugins/protocolbuffers/php/versions) | `v36.2` | `protoc-gen-php` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/pyi`](plugins/protocolbuffers/pyi/versions) | `v36.2` | `protoc-gen-pyi` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/python`](plugins/protocolbuffers/python/versions) | `v36.2` | `protoc-gen-python` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |
| [`protocolbuffers/ruby`](plugins/protocolbuffers/ruby/versions) | `v36.2` | `protoc-gen-ruby` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [protocolbuffers/protobuf](https://github.com/protocolbuffers/protobuf) |

### Connect RPC (`connectrpc/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`connectrpc/dart`](plugins/connectrpc/dart/versions) | `v2.0.0` | `protoc-gen-connect-dart` | `dart` | all 6 | [connectrpc/connect-dart](https://github.com/connectrpc/connect-dart) |
| [`connectrpc/es`](plugins/connectrpc/es/versions) | `v1.7.0` | `protoc-gen-connect-es` | `node` | all 6 | [connectrpc/connect-es](https://github.com/connectrpc/connect-es) |
| [`connectrpc/go`](plugins/connectrpc/go/versions) | `v1.21.0` | `protoc-gen-connect-go` | `go` | all 6 | [connectrpc/connect-go](https://github.com/connectrpc/connect-go) |
| [`connectrpc/gosimple`](plugins/connectrpc/gosimple/versions) | `v1.21.0` | `protoc-gen-connect-go` | `go` | all 6 | [connectrpc/connect-go](https://github.com/connectrpc/connect-go). Alias for `connectrpc/go` (`protoc-gen-connect-go`). Pass `opt: simple` for simple handlers |
| [`connectrpc/kotlin`](plugins/connectrpc/kotlin/versions) | `v0.9.0` | `protoc-gen-connect-kotlin` | `jvm` | all 6 | [connectrpc/connect-kotlin](https://github.com/connectrpc/connect-kotlin) |
| [`connectrpc/py`](plugins/connectrpc/py/versions) | `v0.12.1` | `protoc-gen-connectrpc` | `python` | all 6 | [connectrpc/connect-py](https://github.com/connectrpc/connect-py) |
| [`connectrpc/python`](plugins/connectrpc/python/versions) | `v0.10.1` | `protoc-gen-connectrpc` | `go` | all 6 | [connectrpc/connect-python](https://github.com/connectrpc/connect-python). Frozen, superseded by `connectrpc/py` |
| [`connectrpc/query-es`](plugins/connectrpc/query-es/versions) | `v2.3.1` | `protoc-gen-connect-query` | `node` | all 6 | [connectrpc/connect-query-es](https://github.com/connectrpc/connect-query-es) |
| [`connectrpc/rust`](plugins/connectrpc/rust/versions) | `v0.9.0` | `protoc-gen-connect-rust` | `rust` | all 6 | [connectrpc/connect-rust](https://github.com/connectrpc/connect-rust). Requires `opt: extern_path=...` (e.g. `extern_path=.=crate::proto`) |
| [`connectrpc/swift`](plugins/connectrpc/swift/versions) | `v1.2.3` | `protoc-gen-connect-swift` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [connectrpc/connect-swift](https://github.com/connectrpc/connect-swift) |
| [`connectrpc/swift-mocks`](plugins/connectrpc/swift-mocks/versions) | `v1.2.3` | `protoc-gen-connect-swift-mocks` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [connectrpc/connect-swift](https://github.com/connectrpc/connect-swift) |

### gRPC (`grpc/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`grpc/cpp`](plugins/grpc/cpp/versions) | `v1.84.0` | `grpc_cpp_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/csharp`](plugins/grpc/csharp/versions) | `v1.84.0` | `grpc_csharp_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/go`](plugins/grpc/go/versions) | `v1.6.2` | `protoc-gen-go-grpc` | `go` | all 6 | [grpc/grpc-go](https://github.com/grpc/grpc-go) |
| [`grpc/java`](plugins/grpc/java/versions) | `v1.84.0` | `protoc-gen-grpc-java` | `release` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc-java](https://github.com/grpc/grpc-java) |
| [`grpc/kotlin`](plugins/grpc/kotlin/versions) | `v1.5.0` | `protoc-gen-grpc-kotlin` | `jvm` | all 6 | [grpc/grpc-kotlin](https://github.com/grpc/grpc-kotlin) |
| [`grpc/node`](plugins/grpc/node/versions) | `v1.13.1` | `grpc_node_plugin` | `release` | `linux/amd64`, `linux/arm64`, `darwin/amd64`, `windows/amd64` | [grpc/grpc-node](https://github.com/grpc/grpc-node) |
| [`grpc/objc`](plugins/grpc/objc/versions) | `v1.84.0` | `grpc_objective_c_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/php`](plugins/grpc/php/versions) | `v1.84.0` | `grpc_php_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/python`](plugins/grpc/python/versions) | `v1.84.0` | `grpc_python_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/ruby`](plugins/grpc/ruby/versions) | `v1.84.0` | `grpc_ruby_plugin` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc](https://github.com/grpc/grpc) |
| [`grpc/swift`](plugins/grpc/swift/versions) | `v1.27.6` | `protoc-gen-grpc-swift` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [grpc/grpc-swift](https://github.com/grpc/grpc-swift). `v1` release line (`v2+` moved to `grpc/swift-protobuf`) |
| [`grpc/swift-protobuf`](plugins/grpc/swift-protobuf/versions) | `v2.4.1` | `protoc-gen-grpc-swift-2` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [grpc/grpc-swift-protobuf](https://github.com/grpc/grpc-swift-protobuf) |
| [`grpc/web`](plugins/grpc/web/versions) | `v2.1.1` | `protoc-gen-grpc-web` | `bazel` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [grpc/grpc-web](https://github.com/grpc/grpc-web). Requires `opt: mode=...` (e.g. `import_style=commonjs,mode=grpcwebtext`) |

### gRPC-Gateway & OpenAPI (`grpc-ecosystem/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`grpc-ecosystem/gateway`](plugins/grpc-ecosystem/gateway/versions) | `v2.31.0` | `protoc-gen-grpc-gateway` | `go` | all 6 | [grpc-ecosystem/grpc-gateway](https://github.com/grpc-ecosystem/grpc-gateway) |
| [`grpc-ecosystem/openapiv2`](plugins/grpc-ecosystem/openapiv2/versions) | `v2.31.0` | `protoc-gen-openapiv2` | `go` | all 6 | [grpc-ecosystem/grpc-gateway](https://github.com/grpc-ecosystem/grpc-gateway) |
| [`grpc-ecosystem/openapiv3`](plugins/grpc-ecosystem/openapiv3/versions) | `v2.31.0` | `protoc-gen-openapiv3` | `go` | all 6 | [grpc-ecosystem/grpc-gateway](https://github.com/grpc-ecosystem/grpc-gateway) |

### Protobuf-ES, Protoschema & Legacy PGV/Connect (`bufbuild/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`bufbuild/connect-es`](plugins/bufbuild/connect-es/versions) | `v0.13.0` | `protoc-gen-connect-es` | `node` | all 6 | [bufbuild/connect-es](https://github.com/bufbuild/connect-es). Frozen legacy pre-`connectrpc` (v0) generator. Prefer `bufbuild/es` (v2+) or `connectrpc/es` |
| [`bufbuild/connect-go`](plugins/bufbuild/connect-go/versions) | `v1.10.0` | `protoc-gen-connect-go` | `go` | all 6 | [bufbuild/connect-go](https://github.com/bufbuild/connect-go). Frozen legacy pre-`connectrpc` package. Prefer `connectrpc/go` |
| [`bufbuild/connect-kotlin`](plugins/bufbuild/connect-kotlin/versions) | `v0.1.10` | `protoc-gen-connect-kotlin` | `jvm` | all 6 | [bufbuild/connect-kotlin](https://github.com/bufbuild/connect-kotlin). Frozen, moved to `connectrpc/kotlin` |
| [`bufbuild/connect-query`](plugins/bufbuild/connect-query/versions) | `v0.4.1` | `protoc-gen-connect-query` | `node` | all 6 | [bufbuild/connect-query](https://github.com/bufbuild/connect-query). Frozen legacy v0 generator. Prefer `connectrpc/query-es` |
| [`bufbuild/connect-swift`](plugins/bufbuild/connect-swift/versions) | `v0.7.0` | `protoc-gen-connect-swift` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [connectrpc/connect-swift](https://github.com/connectrpc/connect-swift). Frozen, moved to `connectrpc/swift` |
| [`bufbuild/connect-swift-mocks`](plugins/bufbuild/connect-swift-mocks/versions) | `v0.7.0` | `protoc-gen-connect-swift-mocks` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [connectrpc/connect-swift](https://github.com/connectrpc/connect-swift). Frozen, moved to `connectrpc/swift-mocks` |
| [`bufbuild/connect-web`](plugins/bufbuild/connect-web/versions) | `v0.11.0` | `protoc-gen-connect-web` | `node` | all 6 | [bufbuild/connect-es](https://github.com/bufbuild/connect-es). Frozen legacy Connect-Web generator. Prefer `bufbuild/es` |
| [`bufbuild/es`](plugins/bufbuild/es/versions) | `v2.16.0` | `protoc-gen-es` | `node` | all 6 | [bufbuild/protobuf-es](https://github.com/bufbuild/protobuf-es) |
| [`bufbuild/grpc-py`](plugins/bufbuild/grpc-py/versions) | `v0.4.0` | `protoc-gen-grpc-py` | `python` | all 6 | [bufbuild/protoc-gen-grpc-py](https://github.com/bufbuild/protoc-gen-grpc-py) |
| [`bufbuild/knit-ts`](plugins/bufbuild/knit-ts/versions) | `v0.0.7` | `protoc-gen-knit-ts` | `node` (runtime) | all 6 | [bufbuild/knit-ts](https://github.com/bufbuild/knit-ts) |
| [`bufbuild/protoschema-bigquery`](plugins/bufbuild/protoschema-bigquery/versions) | `v0.1.3` | `protoc-gen-bigquery` | `go` | all 6 | [bufbuild/protoschema-plugins](https://github.com/bufbuild/protoschema-plugins). Frozen at `v0.1.3` (removed upstream in later releases) |
| [`bufbuild/protoschema-jsonschema`](plugins/bufbuild/protoschema-jsonschema/versions) | `v0.6.0` | `protoc-gen-jsonschema` | `go` | all 6 | [bufbuild/protoschema-plugins](https://github.com/bufbuild/protoschema-plugins) |
| [`bufbuild/protoschema-pubsub`](plugins/bufbuild/protoschema-pubsub/versions) | `v0.6.0` | `protoc-gen-pubsub` | `go` | all 6 | [bufbuild/protoschema-plugins](https://github.com/bufbuild/protoschema-plugins) |
| [`bufbuild/py`](plugins/bufbuild/py/versions) | `v0.6.0` | `protoc-gen-py` | `python` | all 6 | [bufbuild/protobuf-py](https://github.com/bufbuild/protobuf-py) |
| [`bufbuild/validate-cpp`](plugins/bufbuild/validate-cpp/versions) | `v1.3.3` | `protoc-gen-validate-cpp` | `go` | all 6 | [bufbuild/protoc-gen-validate](https://github.com/bufbuild/protoc-gen-validate) |
| [`bufbuild/validate-go`](plugins/bufbuild/validate-go/versions) | `v1.3.3` | `protoc-gen-validate-go` | `go` | all 6 | [bufbuild/protoc-gen-validate](https://github.com/bufbuild/protoc-gen-validate) |
| [`bufbuild/validate-java`](plugins/bufbuild/validate-java/versions) | `v1.3.3` | `protoc-gen-validate-java` | `go` | all 6 | [bufbuild/protoc-gen-validate](https://github.com/bufbuild/protoc-gen-validate) |

### Rust `buffa` (`anthropics/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`anthropics/buffa`](plugins/anthropics/buffa/versions) | `v0.9.2` | `protoc-gen-buffa` | `rust` | all 6 | [anthropics/buffa](https://github.com/anthropics/buffa) |
| [`anthropics/connect-rust`](plugins/anthropics/connect-rust/versions) | `v0.7.0` | `protoc-gen-connect-rust` | `rust` | all 6 | [connectrpc/connect-rust](https://github.com/connectrpc/connect-rust). Frozen, moved to `connectrpc/rust` (requires `opt: extern_path=...`) |

### Swift Protobuf (`apple/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`apple/swift`](plugins/apple/swift/versions) | `v1.38.1` | `protoc-gen-swift` | `swift` | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | [apple/swift-protobuf](https://github.com/apple/swift-protobuf) |

### PluginRPC (`pluginrpc/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`pluginrpc/go`](plugins/pluginrpc/go/versions) | `v0.5.0` | `protoc-gen-pluginrpc-go` | `go` | all 6 | [pluginrpc/pluginrpc-go](https://github.com/pluginrpc/pluginrpc-go) |

### Community Generators (`community/*`)

| Plugin | Latest | Entrypoint | Kind | Platforms | Upstream & Notes |
| :--- | :--- | :--- | :--- | :--- | :--- |
| [`community/chrusty-jsonschema`](plugins/community/chrusty-jsonschema/versions) | `v1.4.1` | `protoc-gen-jsonschema` | `go` | all 6 | [chrusty/protoc-gen-jsonschema](https://github.com/chrusty/protoc-gen-jsonschema) |
| [`community/google-gnostic-openapi`](plugins/community/google-gnostic-openapi/versions) | `v0.7.1` | `protoc-gen-openapi` | `go` | all 6 | [google/gnostic](https://github.com/google/gnostic) |
| [`community/mercari-grpc-federation`](plugins/community/mercari-grpc-federation/versions) | `v1.27.0` | `protoc-gen-grpc-federation` | `go` | all 6 | [mercari/grpc-federation](https://github.com/mercari/grpc-federation) |
| [`community/mfridman-go-json`](plugins/community/mfridman-go-json/versions) | `v1.6.0` | `protoc-gen-go-json` | `go` | all 6 | [mfridman/protoc-gen-go-json](https://github.com/mfridman/protoc-gen-go-json) |
| [`community/mitchellh-go-json`](plugins/community/mitchellh-go-json/versions) | `v1.1.0` | `protoc-gen-go-json` | `go` | all 6 | [mitchellh/protoc-gen-go-json](https://github.com/mitchellh/protoc-gen-go-json). Frozen, upstream archived |
| [`community/planetscale-vtprotobuf`](plugins/community/planetscale-vtprotobuf/versions) | `v0.6.0` | `protoc-gen-go-vtproto` | `go` | all 6 | [planetscale/vtprotobuf](https://github.com/planetscale/vtprotobuf) |
| [`community/pseudomuto-doc`](plugins/community/pseudomuto-doc/versions) | `v1.5.1` | `protoc-gen-doc` | `go` | all 6 | [pseudomuto/protoc-gen-doc](https://github.com/pseudomuto/protoc-gen-doc) |
| [`community/roadrunner-server-php-grpc`](plugins/community/roadrunner-server-php-grpc/versions) | `v5.3.0` | `protoc-gen-php-grpc` | `go` | all 6 | [roadrunner-server/grpc](https://github.com/roadrunner-server/grpc) |
| [`community/scalapb-scala`](plugins/community/scalapb-scala/versions) | `v0.11.20` | `protoc-gen-scala` | `jvm` | all 6 | [scalapb/ScalaPB](https://github.com/scalapb/ScalaPB) |
| [`community/scalapb-zio-grpc`](plugins/community/scalapb-zio-grpc/versions) | `v0.6.3` | `protoc-gen-zio` | `jvm` | all 6 | [scalapb/zio-grpc](https://github.com/scalapb/zio-grpc) |
| [`community/stephenh-ts-proto`](plugins/community/stephenh-ts-proto/versions) | `v2.12.4` | `protoc-gen-ts_proto` | `node` (runtime) | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | [stephenh/ts-proto](https://github.com/stephenh/ts-proto) |
| [`community/sudorandom-connect-openapi`](plugins/community/sudorandom-connect-openapi/versions) | `v0.28.0` | `protoc-gen-connect-openapi` | `go` | all 6 | [sudorandom/protoc-gen-connect-openapi](https://github.com/sudorandom/protoc-gen-connect-openapi) |
| [`community/timostamm-protobuf-ts`](plugins/community/timostamm-protobuf-ts/versions) | `v2.11.1` | `protoc-gen-ts` | `node` | all 6 | [timostamm/protobuf-ts](https://github.com/timostamm/protobuf-ts) |

---

## Maintainer Reference

### Repository Layout

- **[`catalog.yaml`](catalog.yaml)**: Declarative index of all 73 plugins (`source`, `kind`, `entrypoint`, `platforms` or `assets`, and kind-specific recipe parameters), the target `registry`, the digest-pinned Linux `base` image, exact pinned `toolchains` (`rust`, `swift`, `dart`, `jvm`, `node`, `bun`, `python`, `uv`), and pinned `sdks` (`swift` static Linux SDK SHA-256).
- **`plugins/<owner>/<plugin>/versions`**: Published version tags in ascending order, one per line (`v1.36.12`, or two-component `v36.2` where upstream releases use two-component numbering), decoupled from `catalog.yaml` so automated version bumps touch one line per file.
- **`plugins/<owner>/<plugin>/files/`**: Optional overlay files copied into an upstream source archive prior to building (for example [`plugins/protocolbuffers/csharp/files/`](plugins/protocolbuffers/csharp/files) provides the Bazel `cc_binary` target upstream `protobuf` omits).
- **[`cmd/catalog`](cmd/catalog/main.go)**: Pipeline CLI (`check`, `plan`, `tree`, `publish`, `bump`, `toolchain`, `target`, `sdk`, `jdk`).

### Recipe Kinds

| Kind | Build Artifact & Process | Platforms | Version Discovery |
| :--- | :--- | :--- | :--- |
| **`go`** | Cross-compiles a Go `main` package with `CGO_ENABLED=0` on a single host for all platforms. | All 6 | Go module proxy (or GitHub releases when `repository` + `tag` + `dir` are set, reading `go.mod` at the tag commit and resolving via proxy pseudo-version). |
| **`node`** | Compiles an npm package's binary via `bun` into a standalone executable per platform on one host. When `runtime: true` (with `script`), bundles the checksum-verified official `node` binary per platform plus `app/node_modules/...`, running `/node app/node_modules/<package>/<script>`. | All 6 (or platforms covered by native addons for `runtime: true`) | npm registry |
| **`release`** | Extracts prebuilt upstream executables from GitHub release archives, Maven Central, or project binary hosts (`assets`, `member`, per-platform `members`), verifying upstream `checksum` digests where published and checking executable OS/arch headers. | Platforms upstream ships | GitHub releases, Maven Central metadata (`maven`), or npm (`npm`) |
| **`bazel`** | Builds a C++ `target` with Bazel from an upstream source `archive` natively on each target OS/arch runner. | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64` | GitHub releases |
| **`swift`** | Builds a SwiftPM `product` natively on each platform runner using the pinned Swift toolchain + `swift.org`'s checksum-verified static Linux SDK (stripping symbols and asserting static linkage on Linux), honoring committed `Package.resolved` lockfiles. | `linux/{amd64,arm64}`, `darwin/{amd64,arm64}` | GitHub releases |
| **`dart`** | Compiles a Dart `main` script via `dart compile exe` natively on each platform runner with the pinned Dart SDK. | All 6 | GitHub releases |
| **`jvm`** | Downloads a checksum-verified (`sha256` or `sha1`) Maven Central artifact (`maven`, optional `classifier`/`extension`) and bundles a per-platform `jlink` runtime built on one host from pinned Adoptium Temurin JDK `modules`, executing `/jre/bin/java -Xmx512m -XX:CompressedClassSpaceSize=64m -XX:ReservedCodeCacheSize=64m -XX:ActiveProcessorCount=2 -Djdk.lang.Process.launchMechanism=FORK -jar <entrypoint>.jar` across all platforms. | All 6 | Maven Central metadata |
| **`python`** | Bundles a per-platform `python-build-standalone` CPython interpreter (`python/bin/python3`, zero symlinks) and installs the `pypi` package + platform wheels on one host via checksum-pinned `uv` bounded by `--exclude-newer <release-publish-time + 1h>`, executing `/python/bin/python3 -I app/<entrypoint>.py`. | All 6 (where wheels exist) | PyPI |
| **`rust`** | Installs a `crate` binary (optional `bin` where the executable differs from `entrypoint`) via `cargo` natively on each platform runner using the pinned Rust toolchain (`musl` static target on Linux, verified static before staging) and requiring a published `Cargo.lock`. | All 6 | crates.io |

### Build, Probe & Linking Invariants

- **CodeGeneratorRequest protocol probe**: Every built platform tree matching the runner host is probed with a synthetic `proto3` `CodeGeneratorRequest` (message pair + service) before staging. Any non-zero exit, malformed `CodeGeneratorResponse`, plugin error string, or empty file list fails the build unless the plugin is marked `silent: true` (for generators like `bufbuild/validate-java` that emit files only when specific custom options are imported) or supplies a probe-only `parameter` (such as `extern_path=.=crate::proto` on `connectrpc/rust`).
- **macOS library hygiene**: Native-built (`bazel`, `rust`, `swift`, `dart`) and bundled-runtime (`jvm`, `python`, and `node (runtime)`'s `node` launcher) `darwin/*` binaries are inspected before staging to guarantee Mach-O linkage references only Apple system libraries (`/usr/lib/...`, `/System/Library/...`) or `@rpath` / `@executable_path` / `@loader_path` libraries bundled strictly inside the plugin tree itself, rejecting accidental runner/Homebrew dylib leaks.
- **Lifecycle controls (`frozen` & `line`)**: Plugins marked `frozen: true` are excluded from `catalog bump` (completed legacy names), and plugins setting `line: v1` (`grpc/swift`) track only that major release line.

### CI, Bump & Publish Pipelines

- **[`publish.yaml`](.github/workflows/publish.yaml)** *(push to `main` or `workflow_dispatch` on `main`)*: `catalog plan` computes `(plugin, version)` pairs lacking a keyless-signed OCI manifest list in GHCR (optionally scoped to a comma-separated subset via `workflow_dispatch` `plugins` / `catalog plan --plugins`). Cross-building kinds (`go`, `node`, `release`, `jvm`, `python`) build all platforms and publish in one job, while native kinds (`bazel`, `swift`, `dart`, `rust`) build per-platform tree artifacts across matrix runners and assemble/publish once all platform trees succeed. `catalog publish` writes the multi-platform index via `ocifs.Publish` (refusing tag-digest overwrites) and signs recursively with keyless `cosign sign`. Already-signed tags are immutable on normal runs. An explicit `workflow_dispatch` on `main` with `republish: true` (or local `catalog publish --force`) opts into rebuilding and overwriting planned existing tags for repair.
- **[`bump.yaml`](.github/workflows/bump.yaml)** *(daily schedule or `workflow_dispatch`)*: Appends newly released upstream versions above each non-`frozen` plugin's current maximum and opens a pull request. Merging triggers `publish`. Historical versions below the highest tag are added manually.
- **[`ci.yaml`](.github/workflows/ci.yaml)** *(pull requests & `main`)*: Runs `gofmt`, `go mod tidy -diff`, `go vet`, `catalog check`, and `PBPLUGINS_LIVE=1 go test ./...` across `ubuntu-24.04`, `ubuntu-24.04-arm`, `macos-15`, and `windows-2025`.
- **Transient HTTP resilience**: Upstream metadata, archive, and checksum fetches retry `429` and `5xx` responses up to 5 times (honoring `Retry-After` up to 60s, otherwise exponential backoff from 1s). All other status codes and transport errors fail immediately.

### Running `cmd/catalog` Locally

```sh
go run ./cmd/catalog check
go run ./cmd/catalog plan --all
go run ./cmd/catalog tree protocolbuffers/go v1.36.12 --platform linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64 --out trees
go run ./cmd/catalog publish protocolbuffers/go v1.36.12 --trees trees
```

`tree` for native kinds (`bazel`, `swift`, `dart`, `rust`) builds the host platform. `publish` requires trees for every platform the plugin serves, `cosign` on `PATH`, and ambient registry credentials (`~/.docker/config.json` or `$DOCKER_CONFIG/config.json`).

---

## License

The catalog build tooling, recipes, workflow definitions, and metadata in this repository are licensed under the **Apache License 2.0**. See [LICENSE](LICENSE).

Packaged upstream `protoc` plugins, along with any bundled language runtimes, Linux base image layers (`gcr.io/distroless/cc-debian13`), or shared libraries distributed inside their GHCR OCI artifacts, are third-party works and remain under their respective upstream licenses and copyright notices. Check each plugin and upstream component repository for its exact license terms before use.
