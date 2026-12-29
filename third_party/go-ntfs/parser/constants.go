package parser

const (
	MAX_RUNLIST_SIZE         = 1000000
	MAX_DECOMPRESSED_FILE    = 1000000
	MAX_IDX_SIZE             = 1000000
	MAX_MFT_ENTRY_SIZE       = 32 * 1024
	MAX_USN_RECORD_SCAN_SIZE = 1024
	MAX_ATTR_NAME_LENGTH     = 1024
	MAX_FILENAME_LENGTH      = 32 * 1024

	// BackupZit: Windows lets an attribute list grow to 256 KiB.
	MAX_ATTRIBUTE_LIST_SIZE = 256 * 1024

	// BackupZit: the index of one directory. 512 MiB hold about five
	// million names.
	MAX_INDEX_SIZE = 512 << 20

	// BackupZit: the smallest entry of a directory index: 16 bytes, a
	// $FILE_NAME of 66 and a name of one character.
	MIN_INDEX_ENTRY_SIZE = 16 + 66 + 2

	ATTR_TYPE_DATA                 = 128
	ATTR_TYPE_ATTRIBUTE_LIST       = 32
	ATTR_TYPE_STANDARD_INFORMATION = 16
	ATTR_TYPE_FILE_NAME            = 48
	ATTR_TYPE_INDEX_ROOT           = 144
	ATTR_TYPE_INDEX_ALLOCATION     = 160
)
