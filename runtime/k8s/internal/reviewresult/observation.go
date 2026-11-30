package reviewresult

const ObservationVersion = "ai-sdlc.review-observation/v1"

// Observation is derived from a provider response before delivery to the worker.
// It contains no source, arguments or model prose and grants no authority.
type Observation struct {
	Version     string         `json:"version"`
	Tools       map[string]int `json:"tools"`
	Verdict     string         `json:"verdict"`
	FinalSHA256 string         `json:"finalSHA256"`
	// Reask is set only when the broker re-asked this turn once because the
	// first answer broke only the answer format. Omitted otherwise, so other
	// observations keep their exact encoding.
	Reask *Reask `json:"reask,omitempty"`
}

// Reask binds a re-asked turn: the digest of the request actually re-sent
// (the journal's request digest stays the first request's) and of the
// refused first response, which never reached the worker.
type Reask struct {
	RequestSHA256       string `json:"requestSHA256"`
	FirstResponseSHA256 string `json:"firstResponseSHA256"`
}

// MatchObservations binds an untrusted summary to ordered provider observations.
// The caller must authenticate the journal and its sequence/response identities.
func MatchObservations(summary Result, evidence []Observation) error {
	if len(evidence) < 2 || len(evidence) > 8 || summary.Iterations != len(evidence) {
		return ErrInvalid
	}
	total := 0
	for i, o := range evidence {
		if o.Version != ObservationVersion || o.Tools == nil {
			return ErrInvalid
		}
		if o.Reask != nil && (!sha256Hex.MatchString(o.Reask.RequestSHA256) || !sha256Hex.MatchString(o.Reask.FirstResponseSHA256)) {
			return ErrInvalid
		}
		if i == len(evidence)-1 {
			if len(o.Tools) != 0 || o.Verdict != summary.Verdict || o.FinalSHA256 != summary.BoundFinalSHA256() {
				return ErrInvalid
			}
		} else {
			if o.Verdict != "" || o.FinalSHA256 != "" || len(o.Tools) == 0 {
				return ErrInvalid
			}
			count := 0
			for name, n := range o.Tools {
				if name != "read_file" && name != "list_dir" && name != "search_text" && name != "code_query" {
					return ErrInvalid
				}
				if n < 1 || n > 4 {
					return ErrInvalid
				}
				count += n
			}
			if count > 4 {
				return ErrInvalid
			}
			total += count
		}
	}
	verdict, err := Verdict(summary.FinalMessage)
	if err != nil || verdict != summary.Verdict || total != summary.ReadCalls {
		return ErrInvalid
	}
	return nil
}
