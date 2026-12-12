// Package sandboximage carries claudeflow's reference sandbox image, so that a
// host that builds it elsewhere — on a sprite — builds the one that shipped
// with this claudeflow.
package sandboximage

import _ "embed"

// Containerfile builds localhost/claudeflow-sandbox, which a project's own
// sandbox image starts FROM.
//
//go:embed Containerfile
var Containerfile []byte

// Tag is what Containerfile is built as.
const Tag = "localhost/claudeflow-sandbox"
