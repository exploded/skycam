package report

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/exploded/nightreport"

	"github.com/exploded/skycam/internal/store/db"
)

func testNight(loc *time.Location) []db.Frame {
	start := time.Date(2026, 10, 23, 20, 10, 0, 0, loc)
	var frames []db.Frame
	for i := 0; i < 600; i++ {
		f := db.Frame{
			TakenAt: start.Add(time.Duration(i) * 50 * time.Second).UnixMilli(), Night: "20261023", Mode: "night",
			ExposureUs: 5e6, Gain: 50, TempC: sql.NullFloat64{Float64: 25, Valid: true},
			SunAlt: -30, MoonIllum: 0.4, SkyLevel: 30, Stars: 500, Roof: "OPEN", Rain: "SAFE",
		}
		switch {
		case i < 60:
			f.Roof, f.Stars = "CLOSED", 5
		case i > 450:
			f.Stars = 40
			f.Cloud = sql.NullFloat64{Float64: 0.92, Valid: true}
		default:
			f.Cloud = sql.NullFloat64{Float64: 0.02, Valid: true}
		}
		frames = append(frames, f)
	}
	return frames
}

func TestRenderNight(t *testing.T) {
	loc, _ := time.LoadLocation("Australia/Melbourne")
	const s3 = "https://deepspaceplace-allsky.s3.ap-southeast-2.amazonaws.com/allsky/"
	r, err := Render(Input{
		Night: "20261023", Loc: loc, Camera: "Test cam", Frames: testNight(loc),
		TimelapseURL: s3 + "videos/allsky-20261023.mp4", KeogramURL: s3 + "keograms/keogram-20261023.jpg",
		StartrailsURL: "startrails-20261023.jpg", // not uploaded: must be left out
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != nightreport.SourceSkycam || r.Night != "2026-10-23" {
		t.Fatalf("source/night = %s/%s", r.Source, r.Night)
	}
	if !strings.HasPrefix(r.Verdict, "Roof open for") || r.Summary != r.Verdict {
		t.Errorf("verdict %q, summary %q", r.Verdict, r.Summary)
	}

	byHeading := map[string]nightreport.Section{}
	for _, s := range r.Sections {
		byHeading[s.Heading] = s
	}
	stars, ok := byHeading["Stars detected per frame"]
	if !ok || stars.Chart == nil {
		t.Fatal("no stars chart")
	}
	if len(stars.Chart.RoofBands) == 0 || stars.Chart.Ref == nil || stars.Chart.RefLabel != "clear-sky baseline" {
		t.Errorf("stars chart lacks roof bands or its baseline: %+v", stars.Chart)
	}
	if stars.Chart.OriginMin != 20*60 || stars.Chart.Series[0].Slot != slotStars {
		t.Errorf("origin %v, slot %d", stars.Chart.OriginMin, stars.Chart.Series[0].Slot)
	}
	if v := byHeading["Timelapse"].Video; v == nil || !strings.HasSuffix(v.Src, "allsky-20261023.mp4") {
		t.Errorf("timelapse = %+v", v)
	}
	imgs := byHeading["Keogram and star trails"].Images
	if len(imgs) != 1 || !imgs[0].Wide {
		t.Errorf("want the keogram alone (star trails not uploaded), got %+v", imgs)
	}
	hourly := byHeading["Hour by hour"].Table
	if hourly == nil || len(hourly.Rows) == 0 || hourly.Rows[0][0] != "20:00" {
		t.Errorf("hourly table = %+v", hourly)
	}
	if !strings.Contains(r.Foot, "Test cam") {
		t.Errorf("foot %q lacks the camera", r.Foot)
	}

	js, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if len(js) > 1<<20 {
		t.Errorf("report is %d bytes; the site caps uploads at 4 MB and a night should be far smaller", len(js))
	}
}

func TestRenderRoofShutNight(t *testing.T) {
	loc, _ := time.LoadLocation("Australia/Melbourne")
	frames := testNight(loc)
	for i := range frames {
		frames[i].Roof, frames[i].Cloud = "CLOSED", sql.NullFloat64{}
	}
	r, err := Render(Input{Night: "20261023", Loc: loc, Frames: frames})
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != "The roof stayed shut all night." || len(r.Pills) != 0 {
		t.Errorf("verdict %q, pills %v", r.Verdict, r.Pills)
	}
	for _, s := range r.Sections {
		if s.Heading == "Timelapse" || s.Heading == "Keogram and star trails" {
			t.Errorf("section %q with no media", s.Heading)
		}
	}
}

func TestRenderNoFrames(t *testing.T) {
	if _, err := Render(Input{Night: "20261023", Loc: time.UTC}); err == nil {
		t.Fatal("want an error for a night with no frames")
	}
}
