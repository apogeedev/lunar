package remote

const (
	CapabilityFileRead = "file-read.v1"
	OpFileRead         = "file.read"

	MaxFileBytes = 128 << 10
	MaxLinkBytes = 4096

	CodeFileNotAllowed   = "file_not_allowed"
	CodeFileNotFound     = "file_not_found"
	CodeFileInaccessible = "file_inaccessible"
	CodeFileNotRegular   = "file_not_regular"
	CodeFileNotText      = "file_not_text"
	CodeFileTooLarge     = "file_too_large"
	CodeFileUnsupported  = "file_read_unsupported"
)

// FileReadArgs comes from the controller. Roots are the current registered
// directories on this relay's machine in this installation. Launch identifies
// the specific launch that owns the run named in Call.Run.
type FileReadArgs struct {
	Target string   `json:"target"`
	Roots  []string `json:"roots"`
	Launch string   `json:"launch"`
}

// FileText is the whole UTF-8 document and its absolute Linux display path.
type FileText struct {
	Path string `json:"path"`
	Text string `json:"text"`
}
