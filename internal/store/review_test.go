package store

import (
	"errors"
	"testing"
)

func TestNULBytesDoNotPoisonAPageOrLookup(t *testing.T) {
	s := open(t)
	body := []byte("{\"snapshot_date\":\"2026-12-16\",\"data\":[{\"member_id\":\"A\",\"first_name\":\"Pa\\u0000t\"},{\"member_id\":\"B\"},\"\xff\"]}")
	if r, err := s.IngestMembers(t.Context(), "lakeshore", body); err != nil || r.Inserted != 2 || r.Rejected != 1 {
		t.Errorf("run = %+v, err = %v", r, err)
	}
	if _, err := s.Get(t.Context(), "lakeshore", "A\x00"); !errors.Is(err, ErrNotFound) {
		t.Errorf("lookup error = %v", err)
	}
}
