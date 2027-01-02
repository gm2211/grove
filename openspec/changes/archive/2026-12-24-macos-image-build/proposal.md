# Make the image with the tools the default, and fix the macOS image build

Building the image on a Mac with Go 1.27.5 failed, since the Nomad build accepts only 1.27.3, and the
scan of the stopped disk skipped the files only the guest's root may read, so it could say "clean"
without reading them. Release R6 states both.

The build script used to run only a Go already installed at 1.27.3 (`GOTOOLCHAIN=local`). It now lets
Go fetch that exact version, on purpose, from proxy.golang.org and checked against sum.golang.org.

This change also moves grove's default Linux runner image, under release R5, whose text is unchanged.
That image runs Linux jobs and holds a private repository's clone token while its source is fetched:

- New digest: `sha256:aad0128e7d7e563ab0e6cb158fa76d53a66df9b734c9a133e0bab8f1b55b5031`
- Built by `.github/workflows/images.yml` on main from bf912dc (the merge of pull request 318), and
  pushed as `sha-bf912dc`: https://github.com/gm2211/grove/actions/runs/51627103028
- Written by `scripts/pin-runner-image.sh`, which reads the digest of that tag from the registry
- Contents: `images/runner` as before, plus Specify and its tools (release R4)
