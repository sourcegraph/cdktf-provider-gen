# cdktf-provider-gen

Terraform CDK providers generator for Go.

## Background

There are several supported ways of consuming Terraform providers or moduels in CDKTF:

> This project is explicitly not tracking the Terraform google Provider version 1:1. In fact, it always tracks latest of ~> 4.0 with every release. If there are scenarios where you explicitly have to pin your provider version, you can do so by generating the provider constructs manually.

[Pre-built providers] works out-of-the-box, but they lack the ability to track specific upstream provider version to meet your organization need. 
Terraform providers are usually not strictly following semver and could introduce breaking changes in minor or patch versions.

On the other hand, you can use the `cdktf-cli` and run `cdktf get` to generate the provider constructs.
This command lacks the ability to cache the generated constructs and you have to re-generate all providers all the time. Having many providers in the project could significantly increase the time it takes to generate the constructs. 

In Go, it does not provide an easy way to make individual provider a separate Go module. This is problematic when you would like to avoid comitting generated codes to your main repository and host them in a separate centralized Git repository for ease of consumption. Then, you would have to make each provider a separate module because providers such as `google` and `aws` are too big and exceed the limit of Go modules proxy.

Additionally, the upstream generator suffers from the problem of packaging duplicated [jsii modules](https://www.npmjs.com/package/jsii-pacmak) in the Go packages under the same CDKTF project. For example, a CDKTF project includes `aws` and `google` providers. The generated `aws` Go package will contain the jsii modules for both `aws` and `google` provider. It has the following problems:

- Bloated binary. The produced Go binary includes duplicate (`N^2` where `N` is the number of providers in the CDKTF project) jsii modules.
- Slow compliation time.
- Slow startup time. The Go program needs to load all the jsii modules during `init` time.

It's not really sustainable to replicate Hashicorp's own infra to publish every [pre-build providers] using [cdktf/cdktf-provider-project] when we just want something simple.

Therefore, we reverse engineer how [cdktf/cdktf-provider-google] generates the standalone Go module [cdktf/cdktf-provider-google-go] and created this project for our use case.

## Installation

We also require `node` and `npm` to be installed.

```sh
go install github.com/sourcegraph/cmd/cdktf-provider-go@main 
```

## Usage

In a GitHub repository `your-org/cdktf-providers`:

```sh
go mod init github.com/your-org/cdktf-providers
mkdir gen
```

Create the config file:

```sh
touch google.yaml
```

```yaml
name: google
provider:
  source: registry.terraform.io/hashicorp/google
  version: "4.69.1"
language: go
target:
  language: go
  moduleName: github.com/your-org/cdktf-providers/gen
  packageName: google
output: gen
```

Run the generator:

```sh
# Optionally use -cdktf-version to specify the version of cdktf to use
cdktf-provider-gen -config google.yml
```

Finally, you will have a Go module created at `gen/google`. Once you push your changes to remote, you can import it with:

```sh
go get github.com/your-org/cdktf-providers/gen/google
```

### Generating only some resources

Go refuses any module whose files exceed 500 MiB, whether it comes from a module proxy or straight from Git. Large providers such as `google` and `google-beta` exceed that limit. List the resources you use under `resources` to generate only those:

```yaml
name: google
provider:
  source: registry.terraform.io/hashicorp/google
  version: "8.12.0"
resources:
  - computeinstance
  - datagooglecomputeimage
target:
  language: go
  moduleName: github.com/your-org/cdktf-providers/gen
  packageName: google
output: gen
```

Each entry is the Go package name of a resource or data source, which is the last element of its import path. Derive it from the Terraform type name by removing underscores, after these adjustments:

- For a resource, drop the provider name prefix when the type starts with it: `google_compute_instance` in the `google` provider is `computeinstance`. In `google-beta`, types such as `google_compute_backend_service_iam_member` don't start with `google_beta_`, so they keep it: `googlecomputebackendserviceiammember`.
- For a data source, prefix the full type name with `data`: data source `google_compute_image` is `datagooglecomputeimage`.

The `provider` package is always generated. The generator removes every other resource before jsii compiles the provider, so the module, its embedded JavaScript bundle, and generation time all shrink. Generation fails if an entry doesn't exist in the provider version, which catches resources that a provider upgrade renamed or removed.

Leave `resources` unset to generate every resource.

## Troubleshooting

### Broken code generation error from `node`

> [!NOTE]
> We are reverse engineering how the upstream work, so it's not guaranteed to work all the time, especially when the upstream changes.

Use the `-keep` flag to retain the intermediate assets:

```sh
export SRC_LOG_LEVEL=debug
cdktf-provider-gen -config google.yml -keep
```

Locate the `tmpDir` from output logs, and `cd` into the directory. You will find the `node` project we use to generate provider code from. 

Then, you can manually run relevant commands to debug the issue:

```sh
npm run compile
npm run pkg:go
```

[pre-built providers]: https://developer.hashicorp.com/terraform/cdktf/concepts/providers#install-pre-built-providerss
[cdktf/cdktf-provider-google]: https://github.com/cdktf/cdktf-provider-google
[cdktf/cdktf-provider-google-go]: https://github.com/cdktf/cdktf-provider-google-go
[cdktf/cdktf-provider-project]: https://github.com/cdktf/cdktf-provider-project
