package proto

import "testing"

func TestOnlyProofLetsAMessageGoAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		known SendEvidence
		want  SendOutcome
	}{
		"nothing is known":                       {SendEvidence{}, SendInDoubt},
		"the answer was lost":                    {SendEvidence{Answer: SendInDoubt}, SendInDoubt},
		"lost, and read back without it":         {SendEvidence{Answer: SendInDoubt, Absent: true}, SendNotTaken},
		"lost, and found":                        {SendEvidence{Answer: SendInDoubt, Written: true}, SendWritten},
		"refused, and found all the same":        {SendEvidence{Answer: SendNotTaken, Written: true}, SendWritten},
		"refused":                                {SendEvidence{Answer: SendNotTaken}, SendNotTaken},
		"still going":                            {SendEvidence{Running: true, Absent: true}, SendRunning},
		"taken":                                  {SendEvidence{Answer: SendWritten}, SendWritten},
		"taken, waiting for the turn":            {SendEvidence{Answer: SendWritten, Queue: EchoQueueHeld}, SendQueued},
		"waiting, and not in the transcript":     {SendEvidence{Queue: EchoQueueHeld, Absent: true}, SendQueued},
		"taken, then let go of":                  {SendEvidence{Answer: SendWritten, Queue: EchoQueueDropped}, SendNotTaken},
		"let go of, and found all the same":      {SendEvidence{Queue: EchoQueueDropped, Written: true}, SendWritten},
		"taken, then lost track of":              {SendEvidence{Answer: SendQueued, Queue: EchoQueueLost}, SendInDoubt},
		"lost track of, and read back without":   {SendEvidence{Answer: SendQueued, Queue: EchoQueueLost, Absent: true}, SendNotTaken},
		"kept by its manager":                    {SendEvidence{Answer: SendKept}, SendKept},
		"queued by its answer, nothing seen yet": {SendEvidence{Answer: SendQueued}, SendQueued},
	} {
		if got := tc.known.Outcome(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
