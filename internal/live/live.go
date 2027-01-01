// Package live is what a worker tells, while it holds a run, to those who follow the run. Nothing keeps these messages:
// whoever misses one reads the log. The text of a run is in them only sealed with the key of the run.
package live

// News says that the log of a run has grown, or that a part of an answer has come.
type News struct {
	// Holder is who holds the run. It is another one each time that the run is taken.
	Holder string `json:"holder"`
	Seq    uint64 `json:"seq,omitempty"`
	// Delta is a sealed Delta.
	Delta []byte `json:"delta,omitempty"`
}

// Delta is a part of the text of an answer that is not in the log yet.
type Delta struct {
	// Answer is the number of the entry with which the call of the model began.
	Answer uint64 `json:"answer"`
	// Part counts the parts of one answer from 0.
	Part int    `json:"part"`
	Text string `json:"text"`
}

// Subject is where the news of a run are told.
func Subject(run string) string { return "odin.live.sleipnir.run." + run }
