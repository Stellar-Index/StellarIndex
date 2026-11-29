package main

import (
	"testing"
	"time"
)

func TestReadSnapshot_KeepsRateTextAndRefusesTheLiveWindow(t *testing.T) {
	live := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	ok := "date,ticker,rate_usd,source\n2026-11-20,EUR,0.911161731207289293849658314350797266,frankfurter-historical\n"
	rows, err := readSnapshot([]byte(ok), live)
	if err != nil || len(rows) != 1 || rows[0].RateUSD != "0.911161731207289293849658314350797266" || rows[0].Source != "frankfurter-historical" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
	for name, body := range map[string]string{
		"live window": "date,ticker,rate_usd,source\n2026-11-22,EUR,0.9,frankfurter-historical\n",
		"bad header":  "day,ticker,rate,source\n2026-11-20,EUR,0.9,frankfurter-historical\n",
		"short row":   "date,ticker,rate_usd,source\n2026-11-20,EUR,0.9\n",
	} {
		if _, err := readSnapshot([]byte(body), live); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if snapshotRun([]byte(ok)) == snapshotRun([]byte(ok+"\n")) {
		t.Error("run id ignores the file's bytes")
	}
}
