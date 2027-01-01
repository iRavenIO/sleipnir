// Package live is what a worker tells, while it holds a run, to those who follow the run. No text of the run is in it.
// Nothing keeps these messages: whoever misses one reads the log.
package live

// News says that the log of a run has grown.
type News struct {
	// Holder is who holds the run. It is another one each time that the run is taken.
	Holder string `json:"holder"`
	Seq    uint64 `json:"seq"`
}

// Subject is where the news of a run are told.
func Subject(run string) string { return "odin.live.sleipnir.run." + run }
