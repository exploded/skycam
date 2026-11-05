// Package report builds the night report as a nightreport.Report: the
// numbers, sentences and chart data for one night. deepspaceplace.com
// renders it at /reports/YYYY-MM-DD beside skyq's imaging report for the
// same night; the Pi writes a copy to products/<night>/report.json.
//
// Every calculation lives here. The site only draws what this package says.
package report

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/exploded/nightreport"

	"github.com/exploded/skycam/internal/analysis"
	"github.com/exploded/skycam/internal/store"
	"github.com/exploded/skycam/internal/store/db"
)

// Input is everything one night's report is drawn from.
type Input struct {
	Night  string // YYYYMMDD
	Loc    *time.Location
	Camera string
	Frames []db.Frame // night-mode frames, in time order
	Events []db.Event
	// Where a browser fetches the night's products: S3 URLs, or "" when a
	// product was not made or is not uploaded. Anything but https is left
	// out, since the site would refuse it.
	TimelapseURL  string
	PosterURL     string
	KeogramURL    string
	StartrailsURL string
	// Now stamps the report; zero means time.Now.
	Now time.Time
}

// Palette slots, one per quantity (nightreport/CHARTS.md rule 3).
const (
	slotStars    = 1
	slotSky      = 2
	slotExposure = 3
	slotTemp     = 4
)

// Render builds the night's report.
func Render(in Input) (nightreport.Report, error) {
	if len(in.Frames) == 0 {
		return nightreport.Report{}, fmt.Errorf("night %s has no frames to report", in.Night)
	}
	loc := in.Loc
	nightDate, err := time.ParseInLocation("20060102", in.Night, loc)
	if err != nil {
		return nightreport.Report{}, fmt.Errorf("night %q: %w", in.Night, err)
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	t0 := time.UnixMilli(in.Frames[0].TakenAt).In(loc)
	t1 := time.UnixMilli(in.Frames[len(in.Frames)-1].TakenAt).In(loc)
	origin := t0.Truncate(time.Hour)
	if origin.After(t0) {
		origin = origin.Add(-time.Hour)
	}
	span := math.Max(60, math.Ceil(t1.Sub(origin).Minutes()/60)*60)
	minutes := func(ms int64) float64 { return time.UnixMilli(ms).Sub(origin).Minutes() }
	originMin := float64(origin.Hour()*60 + origin.Minute())

	var stars, sky, exp, temp []nightreport.Pt
	var roofBands []nightreport.Band
	var open, dark, clear, cloudKnown float64
	var bandStart = -1.0
	tempLo, tempHi := math.Inf(1), math.Inf(-1)
	bestMag := math.NaN()
	for i, f := range in.Frames {
		m := minutes(f.TakenAt)
		stars = append(stars, nightreport.Pt{M: m, V: float64(f.Stars)})
		sky = append(sky, nightreport.Pt{M: m, V: f.SkyLevel})
		exp = append(exp, nightreport.Pt{M: m, V: float64(f.ExposureUs) / 1e6})
		if f.TempC.Valid {
			temp = append(temp, nightreport.Pt{M: m, V: f.TempC.Float64})
			tempLo, tempHi = math.Min(tempLo, f.TempC.Float64), math.Max(tempHi, f.TempC.Float64)
		}
		// Time each frame stands for: up to the next frame, at most 2 min.
		dt := 0.0
		if i+1 < len(in.Frames) {
			dt = math.Min(2, minutes(in.Frames[i+1].TakenAt)-m)
		}
		if f.Roof == "OPEN" {
			open += dt
		}
		if f.SunAlt < analysis.DarkSunAlt && f.Roof == "OPEN" {
			dark += dt
			if mag := store.Value(f.SkyMag); !math.IsNaN(mag) && (math.IsNaN(bestMag) || mag > bestMag) {
				bestMag = mag
			}
		}
		if f.Cloud.Valid {
			cloudKnown += dt
			if f.Cloud.Float64 < analysis.ClearBelow {
				clear += dt
			}
		}
		// Hatch only where the roof is known shut or moving; unknown gets
		// no band (skyq's rule — a roof opened by hand must not read shut).
		shut := f.Roof == "CLOSED" || f.Roof == "OPENING" || f.Roof == "CLOSING"
		switch {
		case shut && bandStart < 0:
			bandStart = m
		case !shut && bandStart >= 0:
			roofBands = append(roofBands, nightreport.Band{M0: bandStart, M1: m})
			bandStart = -1
		}
	}
	if bandStart >= 0 {
		roofBands = append(roofBands, nightreport.Band{M0: bandStart, M1: minutes(in.Frames[len(in.Frames)-1].TakenAt)})
	}

	camera := in.Camera
	if camera == "" {
		camera = "all-sky camera"
	}
	v := verdict(open, dark, clear, cloudKnown)
	r := nightreport.Report{
		Schema:  nightreport.Schema,
		Source:  nightreport.SourceSkycam,
		Night:   nightDate.Format("2006-01-02"),
		Title:   "All-sky camera",
		Verdict: v,
		Summary: v,
		Foot: fmt.Sprintf("skycam · %s · %d frames %s–%s. Cloud and roof state come from the all-sky camera on the observatory Pi. All times are local.",
			camera, len(in.Frames), t0.Format("15:04"), t1.Format("15:04")),
		GeneratedAt: now.UTC(),
	}
	if open >= 1 {
		r.Pills = append(r.Pills, "Roof open "+hm(open))
	}
	if cloudKnown >= 1 {
		r.Pills = append(r.Pills, "Clear "+pct(clear, cloudKnown))
	}
	r.Stats = []nightreport.Stat{
		{K: "Frames", V: fmt.Sprint(len(in.Frames)), Small: t0.Format("15:04") + "–" + t1.Format("15:04")},
		{K: "Roof open", V: hm(open)},
		{K: "Clear", V: pct(clear, cloudKnown), Small: "of " + hm(cloudKnown) + " measured"},
		{K: "Moon", V: fmt.Sprintf("%.0f%%", in.Frames[len(in.Frames)/2].MoonIllum*100), Small: "lit at midnight"},
	}
	if !math.IsNaN(bestMag) {
		r.Stats = append(r.Stats, nightreport.Stat{K: "Darkest sky", V: fmt.Sprintf("%.2f", bestMag), Small: "relative mag"})
	}
	if !math.IsInf(tempLo, 0) {
		r.Stats = append(r.Stats, nightreport.Stat{K: "Sensor", V: fmt.Sprintf("%.0f–%.0f °C", tempLo, tempHi)})
	}

	if https(in.TimelapseURL) {
		vid := &nightreport.Video{Src: in.TimelapseURL}
		if https(in.PosterURL) {
			vid.Poster = in.PosterURL
		}
		r.Sections = append(r.Sections, nightreport.Section{Heading: "Timelapse", Video: vid})
	}

	chart := func(h int, ymax float64, yfmt, ylabel string, s nightreport.Series) *nightreport.Chart {
		return &nightreport.Chart{
			H: h, YMax: ymax, YTicks: 4, YFmt: yfmt, YLabel: ylabel, GapMin: 6,
			SpanMin: span, OriginMin: originMin, Hover: "num",
			Series: []nightreport.Series{s},
		}
	}

	// Stars: the cloud signal. The baseline rule is the clear-sky count the
	// cloud estimate divides by, when there is one.
	starsChart := chart(260, niceMax(maxV(stars), 4), "0", "Stars detected",
		nightreport.Series{Name: "Stars", Label: "stars", Slot: slotStars, Pts: stars})
	starsChart.RoofBands = roofBands
	if b := baseline(in.Frames); b > 0 {
		starsChart.Ref, starsChart.RefLabel = &b, "clear-sky baseline"
	}
	starsSection := nightreport.Section{
		Heading: "Stars detected per frame",
		Notes: []string{"The cloud signal: a clear, dark sky shows hundreds of stars and cloud hides them. Counted only where " +
			"the sky is brighter than the telescope and roof, so the count is comparable through the night but not between cameras."},
		Chart: starsChart,
	}
	if len(roofBands) > 0 {
		starsSection.Notes = append(starsSection.Notes, "Hatched columns: the roof was shut or moving, so the camera saw the roof, not the sky.")
	}
	r.Sections = append(r.Sections, starsSection,
		nightreport.Section{
			Heading: "Sky background",
			Notes:   []string{"Median sky level between the stars, in camera units. It rises with moonlight, twilight and cloud lit by town."},
			Chart: chart(210, niceMax(maxV(sky), 4), "0", "Sky background (ADU)",
				nightreport.Series{Name: "Sky level", Label: "sky", Slot: slotSky, Pts: sky}),
		},
		nightreport.Section{
			Heading: "Exposure",
			Notes:   []string{"What the auto‑exposure chose for each frame."},
			Chart: chart(210, niceMax(maxV(exp), 4), "auto", "Exposure (s)",
				nightreport.Series{Name: "Exposure", Label: "exp", Slot: slotExposure, Pts: exp}),
		},
	)
	if len(temp) > 0 && tempLo >= 0 {
		r.Sections = append(r.Sections, nightreport.Section{
			Heading: "Camera sensor temperature",
			Chart: chart(210, niceMax(tempHi, 4), "0", "Sensor temperature (°C)",
				nightreport.Series{Name: "Sensor", Label: "°C", Slot: slotTemp, Pts: temp}),
		})
	}

	var images []nightreport.Image
	if https(in.KeogramURL) {
		images = append(images, nightreport.Image{Src: in.KeogramURL, Alt: "Keogram of the night", Caption: "Keogram", Wide: true})
	}
	if https(in.StartrailsURL) {
		images = append(images, nightreport.Image{Src: in.StartrailsURL, Alt: "Star trails", Caption: "Star trails"})
	}
	if len(images) > 0 {
		r.Sections = append(r.Sections, nightreport.Section{
			Heading: "Keogram and star trails",
			Notes: []string{"The keogram is the centre column of every frame, left to right through the night. " +
				"The star trails stack the dark frames with the roof open."},
			Images: images,
		})
	}

	hourly := nightreport.Section{
		Heading: "Hour by hour",
		Table: &nightreport.Table{
			Columns: []string{"Hour", "Frames", "Stars (mean)", "Cloud", "Roof", "Exposure"},
			Rows:    hours(in.Frames, loc),
		},
	}
	for _, e := range in.Events {
		ev := nightreport.Event{Time: time.UnixMilli(e.StartedAt).In(loc).Format("15:04"), Kind: e.Kind, Detail: e.Note}
		if e.Kind == "live" {
			ev.Detail = "Live view; no stills"
			if e.EndedAt.Valid {
				ev.Detail += " for " + hm(float64(e.EndedAt.Int64-e.StartedAt)/60000)
			}
		}
		hourly.Events = append(hourly.Events, ev)
	}
	r.Sections = append(r.Sections, hourly)

	return r, r.Validate()
}

func https(u string) bool { return strings.HasPrefix(u, "https://") }

func verdict(open, dark, clear, known float64) string {
	switch {
	case open < 1:
		return "The roof stayed shut all night."
	case known < 1:
		return fmt.Sprintf("Roof open for %s; not dark enough, or no clear-sky baseline yet, to judge cloud.", hm(open))
	}
	return fmt.Sprintf("Roof open for %s. Clear for %s of the %s measured (%s).", hm(open), hm(clear), hm(known), pct(clear, known))
}

// baseline estimates the clear-sky star count the cloud figures used,
// working back from frames where both are known: cloud = 1 − stars/base.
func baseline(frames []db.Frame) float64 {
	var vals []float64
	for _, f := range frames {
		if f.Cloud.Valid && f.Cloud.Float64 > 0.01 && f.Cloud.Float64 < 0.99 {
			vals = append(vals, float64(f.Stars)/(1-f.Cloud.Float64))
		}
	}
	if len(vals) == 0 {
		return 0
	}
	sort.Float64s(vals)
	return math.Round(vals[len(vals)/2])
}

// hours is the hour-by-hour table: hour, frames, mean stars, cloud, roof,
// mean exposure.
func hours(frames []db.Frame, loc *time.Location) [][]string {
	type acc struct {
		n, stars, cloudN, open int
		cloud                  float64
		exp                    int64
	}
	var order []string
	byHour := map[string]*acc{}
	for _, f := range frames {
		k := time.UnixMilli(f.TakenAt).In(loc).Format("15:00")
		a := byHour[k]
		if a == nil {
			a = &acc{}
			byHour[k] = a
			order = append(order, k)
		}
		a.n++
		a.stars += int(f.Stars)
		a.exp += f.ExposureUs
		if f.Cloud.Valid {
			a.cloud += f.Cloud.Float64
			a.cloudN++
		}
		if f.Roof == "OPEN" {
			a.open++
		}
	}
	var rows [][]string
	for _, k := range order {
		a := byHour[k]
		cloud := "—"
		if a.cloudN > 0 {
			c := a.cloud / float64(a.cloudN)
			cloud = fmt.Sprintf("%.0f%% · %s", c*100, analysis.Sky(c))
		}
		var roof string
		switch {
		case a.open == a.n:
			roof = "open"
		case a.open == 0:
			roof = "shut/unknown"
		default:
			roof = fmt.Sprintf("open %d/%d", a.open, a.n)
		}
		rows = append(rows, []string{k, fmt.Sprint(a.n), fmt.Sprint(a.stars / a.n), cloud, roof,
			trimFloat(float64(a.exp)/float64(a.n)/1e6) + " s"})
	}
	return rows
}

func maxV(p []nightreport.Pt) float64 {
	m := 0.0
	for _, x := range p {
		m = math.Max(m, x.V)
	}
	return m
}

// niceMax rounds v up to a value that splits into ticks evenly.
func niceMax(v float64, ticks int) float64 {
	if v <= 0 || math.IsNaN(v) {
		return float64(ticks)
	}
	step := v / float64(ticks)
	mag := math.Pow(10, math.Floor(math.Log10(step)))
	for _, k := range []float64{1, 2, 2.5, 5, 10} {
		if k*mag >= step {
			return k * mag * float64(ticks)
		}
	}
	return 10 * mag * float64(ticks)
}

func trimFloat(v float64) string {
	switch {
	case v >= 10:
		return fmt.Sprintf("%.0f", v)
	case v >= 1:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func hm(minutes float64) string {
	m := int(math.Round(minutes))
	return fmt.Sprintf("%dh %02dm", m/60, m%60)
}

func pct(a, b float64) string {
	if b <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", 100*a/b)
}
