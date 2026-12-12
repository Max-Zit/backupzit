package api

const (
	RunTapeInventory = "tape_inventory"
	RunTapeLabel     = "tape_label"
)

type TapeMedia struct {
	Barcode string `json:"barcode,omitempty"`
	UUID    string `json:"uuid,omitempty"`
	Pool    string `json:"pool,omitempty"`
	SetID   string `json:"set_id,omitempty"`
	Seq     int    `json:"seq,omitempty"`
	Slot    int    `json:"slot,omitempty"`
	InDrive bool   `json:"in_drive,omitempty"`
	Labeled bool   `json:"labeled"`
	// Blank: the label was read and the tape holds no data (a tape that is
	// not Labeled, Blank or Foreign was not read: its state is not known).
	Blank        bool  `json:"blank,omitempty"`
	Foreign      bool  `json:"foreign,omitempty"`
	Full         bool  `json:"full,omitempty"`
	BytesWritten int64 `json:"bytes_written,omitempty"`
}

type TapeInventory struct {
	Changer     bool        `json:"changer"`
	Slots       int         `json:"slots"`
	Media       []TapeMedia `json:"media"`
	DriveLoaded bool        `json:"drive_loaded"`
	Error       string      `json:"error,omitempty"`
}

type TapeSession struct {
	SetID     string      `json:"set_id"`
	Session   int         `json:"session"`
	Full      bool        `json:"full"`
	Tapes     []TapeMedia `json:"tapes"`
	Records   int         `json:"records"`
	Bytes     int64       `json:"bytes"`
	Snapshots []string    `json:"snapshots"`
}

type TapeWait struct {
	RunID       int64  `json:"run_id"`
	Pool        string `json:"pool"`
	WantUUID    string `json:"want_uuid,omitempty"`
	WantBarcode string `json:"want_barcode,omitempty"`
	WantSeq     int    `json:"want_seq,omitempty"`
	Reason      string `json:"reason"`
} // reason: "blank" (need a blank/recyclable tape) or "tape" (need a specific tape)
