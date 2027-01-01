# `grove dispatch` can name a job's image

## Why

A build can run in its repository's own toolchain image, but only the API could ask for one. From a
shell, a Linux job always ran in the pool's runner image, which has no Rust or Node.

## What Changes

- `grove dispatch --image <ref>` sets the request's `environment.image`.
- S11 is unchanged in what it promises: the control plane still refuses an image the pool doesn't
  allow and pins a tag to its digest. The requirement now also names the CLI and its test.

## Impact

- Affected specs: dispatch (S11, bindings and one test added)
- Affected code: internal/cli/dispatch.go
