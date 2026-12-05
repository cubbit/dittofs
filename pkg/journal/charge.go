package journal

// WriteCharge returns the record bytes a write of n payload bytes can append
// to the journal, whatever room its stream's active segment holds: its split
// at the segment cap as if the stream had no room, plus the one record a split
// straddling a partly filled segment appends beyond it. A reservation sized by
// it covers every room its writes can find.
func (j *Journal) WriteCharge(n int64) int64 {
	if j.core == nil {
		return 0
	}
	return j.core.WriteCharge(n)
}
