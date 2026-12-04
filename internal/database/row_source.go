package database

// Row provenance values stored in the ticker_data.src column (MGT-018). A row
// written before this column existed has src NULL, which reads as "unknown".
const (
	RowSourceLive     = 0 // collected by the live poll
	RowSourceIntraday = 1 // recovered from the intraday history route
	RowSourceEOD      = 2 // recovered from the end-of-day archive
)

// RowSourceUnknown is the value a pre-MGT-018 row reads as (SQL NULL).
const RowSourceUnknown = -1
