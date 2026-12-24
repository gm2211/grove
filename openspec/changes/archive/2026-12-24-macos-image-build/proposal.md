# Build a macOS image with its pinned Go and scan all of it

Building the image on a Mac with Go 1.27.5 failed, since the Nomad build accepts only 1.27.3, and the
scan of the stopped disk skipped the files only the guest's root may read, so it could say "clean"
without reading them. Release R6 states both.
