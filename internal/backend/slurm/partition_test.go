package slurm

import "testing"

func TestSacctRowPartition(t *testing.T) {
	s := &Slurm{}
	r, ok := s.parseSacctRow("COMPLETED|0:0|2026-10-03T10:00:00|2026-10-03T10:10:00|n1|77|600|cpu=4,node=1|bigmem")
	if !ok || r.Partition != "bigmem" || r.Elapsed != 600 {
		t.Errorf("row = %+v ok=%v", r, ok)
	}
	r, _ = s.parseSacctRow("COMPLETED|0:0|2026-10-03T10:00:00|2026-10-03T10:10:00|n1|77|600|cpu=4,node=1")
	if r.Partition != "" {
		t.Errorf("old format: partition = %q", r.Partition)
	}
}
