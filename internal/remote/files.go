package remote

const (
	CapabilityFileRead     = "file-read.v1"
	OpFileRead             = "file.read"
	CapabilityFileDownload = "file-download.v1"
	OpFileDownload         = "file.download"

	MaxFileBytes          = 128 << 10
	MaxLinkBytes          = 4096
	MaxDownloadBytes      = 1 << 30
	MaxDownloadChunkBytes = 512 << 10

	CodeFileNotAllowed   = "file_not_allowed"
	CodeFileNotFound     = "file_not_found"
	CodeFileInaccessible = "file_inaccessible"
	CodeFileNotRegular   = "file_not_regular"
	CodeFileNotText      = "file_not_text"
	CodeFileTooLarge     = "file_too_large"
	CodeFileUnsupported  = "file_read_unsupported"
	CodeFileChanged      = "file_changed"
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

// FileDownloadArgs identifies a link and the byte offset to download.
// Roots classify the resolved path. Version is required at nonzero offsets.
type FileDownloadArgs struct {
	Target  string   `json:"target"`
	Roots   []string `json:"roots"`
	Launch  string   `json:"launch"`
	Offset  int64    `json:"offset"`
	Version string   `json:"version,omitempty"`
	Inspect bool     `json:"inspect,omitempty"`
}

// FileDownload is the metadata and optional raw chunk (base64 in JSON).
type FileDownload struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Version string `json:"version"`
	Outside bool   `json:"outside"`
	Data    []byte `json:"data,omitempty"`
}
