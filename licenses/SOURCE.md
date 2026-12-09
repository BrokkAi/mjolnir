# Corresponding Source

Each official Mjolnir artifact identifies its version as `X.Y.Z`. The complete
corresponding source for that artifact, including the build and release scripts,
is the Git tag `vX.Y.Z` in the Mjolnir repository:

https://github.com/BrokkAi/mjolnir/releases/tag/vX.Y.Z

Replace `X.Y.Z` with the version printed by `mj --version`. The release page
provides source archives for that exact tag. The repository history is also
available at:

https://github.com/BrokkAi/mjolnir

Mjolnir and its voice worker are licensed under `GPL-3.0-only`; `LICENSE`
contains the GNU GPL version 3 text. `THIRD_PARTY_GO_NOTICES.txt` carries the
license files of the Go standard library and of every Go module linked into the
binaries. `SUPPLEMENTAL_THIRD_PARTY_NOTICES.txt` and the other files in this
directory cover the embedded web UI's font and npm packages, what Mjolnir
downloads at run time, and standalone notices that Go module metadata does not
represent.

Both reports are generated during GitHub release packaging and included
alongside this file in release archives, not stored in the source checkout. The
audited upstream texts remain source inputs.

The local Guardian model uses a native ONNX Runtime,
downloaded from official pinned upstream artifacts.
The verified runtime cache contains its upstream license and third-party notice
texts; Windows also retains the DirectML redistribution licenses beside its DLL.
The source URLs, versions and checksums are in
`go/internal/githubrelevance/data/onnx_runtime/runtime.json`.
