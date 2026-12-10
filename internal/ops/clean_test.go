package ops

import (
	"testing"
	"time"
)

func TestCleanCutoff(t *testing.T) {
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		in      string
		want    time.Time
		wantErr bool
	}{
		{in: "72h", want: now.Add(-72 * time.Hour)},
		{in: "7d", want: now.Add(-7 * 24 * time.Hour)},
		{in: "-1h", wantErr: true},
		{in: "-7d", wantErr: true},
		{in: "NaNd", wantErr: true},
		{in: "0s", wantErr: true},
		{in: "x", wantErr: true},
	}
	for _, tt := range tests {
		got, err := CleanCutoff(now, tt.in)
		if (err != nil) != tt.wantErr {
			t.Errorf("CleanCutoff(%q): err = %v, wantErr %v", tt.in, err, tt.wantErr)
			continue
		}
		if !tt.wantErr && !got.Equal(tt.want) {
			t.Errorf("CleanCutoff(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}
