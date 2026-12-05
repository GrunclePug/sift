package spatial

import (
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/grunclepug/sift/internal/media"
	"github.com/grunclepug/sift/internal/store"
)

const (
	layoutFolders  = "folders"
	layoutTimeline = "timeline"
	layoutGrid     = "grid"
	layoutSphere   = "sphere"
)

// Controls holds parsed, validated control values for a projection request.
type Controls struct {
	Layout    string
	GroupBy   string
	Creator   string
	Platform  string
	MediaType string
	Category  string
	Search    string
	Spacing   float64
	Error     string
}

// DefaultControls returns initial control settings.
func DefaultControls() Controls {
	return Controls{
		Layout:  layoutFolders,
		GroupBy: "auto",
		Spacing: 1.25,
	}
}

// ParseControls applies incoming wire control_values onto base controls.
func ParseControls(base Controls, raw map[string]any) Controls {
	c := base
	c.Error = ""
	if len(raw) == 0 {
		return c
	}
	if v, ok := asString(raw["layout"]); ok {
		switch v {
		case layoutFolders, layoutTimeline, layoutGrid, layoutSphere:
			c.Layout = v
		default:
			c.Error = fmt.Sprintf("unknown layout %q", v)
		}
	}
	if v, ok := asString(raw["group_by"]); ok {
		switch v {
		case "auto", "none", "creator", "category", "platform", "month":
			c.GroupBy = v
		default:
			c.Error = fmt.Sprintf("unknown group_by %q", v)
		}
	}
	if v, ok := asString(raw["creator"]); ok {
		c.Creator = v
	}
	if v, ok := asString(raw["platform"]); ok {
		c.Platform = v
	}
	if v, ok := asString(raw["media_type"]); ok {
		c.MediaType = v
	}
	if v, ok := asString(raw["category"]); ok {
		c.Category = v
	}
	if v, ok := asString(raw["search"]); ok {
		c.Search = strings.TrimSpace(v)
	}
	if v, ok := asFloat(raw["spacing"]); ok {
		if v < 1.0 {
			v = 1.0
		}
		if v > 4.0 {
			v = 4.0
		}
		c.Spacing = v
	}
	return c
}

// BuildFilter converts Controls into a store.ItemFilter for approved media.
func (c Controls) BuildFilter(limit, offset int) store.ItemFilter {
	f := store.ItemFilter{
		Statuses: []string{store.StatusApproved},
		Query:    c.Search,
		Sort:     "newest",
		Limit:    limit,
		Offset:   offset,
	}
	if c.Creator != "" && c.Creator != "all" {
		f.CreatorSlug = c.Creator
	}
	if c.Platform != "" && c.Platform != "all" {
		f.Platform = c.Platform
	}
	if c.MediaType != "" && c.MediaType != "all" {
		f.MediaType = c.MediaType
	}
	if c.Category != "" && c.Category != "all" {
		f.Category = c.Category
	}
	return f
}

// BuildSnapshot projects approved items into 3D space and constructs the panel.
func BuildSnapshot(
	items []store.Item,
	total int,
	offset int,
	limit int,
	creators []store.Creator,
	categories []store.Category,
	ctrl Controls,
	mediaDir string,
	spatialPrefix string,
	withPointKeys bool,
	prevRev uint64,
	prevSchemaHash uint64,
) (CatalogSnapshot, uint64, uint64) {
	spacing := float32(ctrl.Spacing)
	if spacing < 1.0 {
		spacing = 1.0
	}

	var axisLabels [3]*string
	var points []ProjectionPoint

	switch ctrl.Layout {
	case layoutTimeline:
		axisLabels = [3]*string{new("Creator"), new("Published"), new("Category")}
		points = projectTimeline(items, spacing, ctrl.GroupBy, mediaDir, spatialPrefix, withPointKeys)
	case layoutGrid:
		axisLabels = [3]*string{new("Column"), new("Row"), new("Depth")}
		points = projectGrid(items, spacing, ctrl.GroupBy, mediaDir, spatialPrefix, withPointKeys)
	case layoutSphere:
		axisLabels = [3]*string{new("X"), new("Y"), new("Z")}
		points = projectSphere(items, spacing, mediaDir, spatialPrefix, withPointKeys)
	default:
		axisLabels = [3]*string{new("Creator"), new("Platform"), new("Type")}
		points = projectFolders(items, spacing, ctrl.GroupBy, mediaDir, spatialPrefix, withPointKeys)
	}

	widgets := buildWidgets(ctrl, creators, categories)
	schemaHash := hashWidgetSchema(widgets)
	rev := prevRev
	if rev == 0 {
		rev = 1
	} else if schemaHash != prevSchemaHash {
		rev++
	}

	var errPtr *string
	if ctrl.Error != "" {
		errPtr = new(ctrl.Error)
	}

	summary := fmt.Sprintf("%s  %d pts", layoutTitle(ctrl.Layout), len(points))
	stats := []StatLine{
		{Label: "shown", Value: fmt.Sprintf("%d / %d", len(points), total)},
		{Label: "creators", Value: strconv.Itoa(len(creators))},
	}
	if ctrl.Search != "" {
		stats = append(stats, StatLine{Label: "search", Value: ctrl.Search})
	}

	snap := CatalogSnapshot{
		Panel: ControlPanel{
			Revision: rev,
			Title:    "sift",
			Summary:  summary,
			Stats:    stats,
			Error:    errPtr,
			Widgets:  widgets,
		},
		Projection: ProjectionPage{
			AxisLabels: axisLabels,
			Offset:     offset,
			Limit:      limit,
			Total:      total,
			Points:     points,
		},
	}
	return snap, rev, schemaHash
}

func projectFolders(items []store.Item, spacing float32, groupBy, mediaDir, spatialPrefix string, withKeys bool) []ProjectionPoint {
	type bucketKey struct {
		x, y, z string
	}

	keyFor := func(it store.Item) (bucketKey, string) {
		switch groupBy {
		case "creator":
			return bucketKey{x: it.CreatorName, y: "", z: ""}, it.CreatorName
		case "category":
			cat := primaryCategory(it)
			return bucketKey{x: cat, y: "", z: ""}, cat
		case "platform":
			return bucketKey{x: it.Platform, y: "", z: ""}, it.Platform
		case "month":
			m := groupKeyFor(it, "month")
			return bucketKey{x: m, y: "", z: ""}, m
		default:
			return bucketKey{x: it.CreatorName, y: it.Platform, z: it.MediaType}, fmt.Sprintf("%s/%s/%s", it.CreatorSlug, it.Platform, it.MediaType)
		}
	}

	xSet := make(map[string]struct{})
	ySet := make(map[string]struct{})
	zSet := make(map[string]struct{})
	bucketTotals := make(map[bucketKey]int)
	for _, it := range items {
		k, _ := keyFor(it)
		xSet[k.x] = struct{}{}
		ySet[k.y] = struct{}{}
		zSet[k.z] = struct{}{}
		bucketTotals[k]++
	}

	xIdx := indexMap(sortedKeys(xSet))
	yIdx := indexMap(sortedKeys(ySet))
	zIdx := indexMap(sortedKeys(zSet))

	bucketSeen := make(map[bucketKey]int, len(bucketTotals))
	useGroups := groupBy != "none"
	points := make([]ProjectionPoint, 0, len(items))
	for _, it := range items {
		k, gKey := keyFor(it)
		posInSlot := bucketSeen[k]
		bucketSeen[k] = posInSlot + 1
		slotTotal := bucketTotals[k]

		ix := xIdx[k.x]
		iy := yIdx[k.y]
		iz := zIdx[k.z]
		ox, oy, oz := packBlockOffset(posInSlot, slotTotal, spacing)

		cellStep := float32(6.0) * spacing
		px := float32(ix)*cellStep + ox
		py := float32(iy)*cellStep + oy
		pz := float32(iz)*cellStep + oz

		pt, ok := makePoint(it, [3]float32{px, py, pz}, [3]*string{new(it.CreatorName), new(it.Platform), new(it.MediaType)}, mediaDir, spatialPrefix, withKeys)
		if !ok {
			continue
		}
		if useGroups {
			pt.Group = &PointGroup{
				Key:    gKey,
				Index:  [3]uint32{uint32(ix), uint32(iy), uint32(iz)},
				Offset: [3]float32{ox, oy, oz},
			}
		}
		points = append(points, pt)
	}
	return points
}

func projectTimeline(items []store.Item, spacing float32, groupBy, mediaDir, spatialPrefix string, withKeys bool) []ProjectionPoint {
	creators := uniqueSorted(items, func(it store.Item) string { return it.CreatorName })
	cats := uniqueSorted(items, primaryCategory)
	creatorIdx := indexMap(creators)
	catIdx := indexMap(cats)

	// Track per-(creator, category) vertical rank so items stack cleanly chronologically.
	counts := make(map[[2]int]int)
	points := make([]ProjectionPoint, 0, len(items))
	for _, it := range items {
		cx := creatorIdx[it.CreatorName]
		cz := catIdx[primaryCategory(it)]
		rank := counts[[2]int{cx, cz}]
		counts[[2]int{cx, cz}] = rank + 1

		px := float32(cx) * 3.0 * spacing
		py := float32(rank) * spacing
		pz := float32(cz) * 3.0 * spacing

		dateLabel := itemDateLabel(it)
		pt, ok := makePoint(it, [3]float32{px, py, pz}, [3]*string{new(it.CreatorName), new(dateLabel), new(primaryCategory(it))}, mediaDir, spatialPrefix, withKeys)
		if !ok {
			continue
		}
		if groupBy != "none" && groupBy != "auto" {
			pt.Group = buildFlatGroup(it, groupBy, rank, spacing, creatorIdx, catIdx)
		}
		points = append(points, pt)
	}
	return points
}

func projectGrid(items []store.Item, spacing float32, groupBy, mediaDir, spatialPrefix string, withKeys bool) []ProjectionPoint {
	n := len(items)
	if n == 0 {
		return nil
	}
	cols := max(1, int(math.Ceil(math.Sqrt(float64(n)*1.6))))
	rows := (n + cols - 1) / cols
	halfCols := float32(cols-1) / 2.0
	halfRows := float32(rows-1) / 2.0

	points := make([]ProjectionPoint, 0, n)
	for i, it := range items {
		col := i % cols
		row := i / cols
		px := (float32(col) - halfCols) * spacing
		py := (halfRows - float32(row)) * spacing
		pz := float32(0)

		pt, ok := makePoint(it, [3]float32{px, py, pz}, [3]*string{new(strconv.Itoa(col + 1)), new(strconv.Itoa(row + 1)), new(it.CreatorName)}, mediaDir, spatialPrefix, withKeys)
		if !ok {
			continue
		}
		if groupBy != "none" && groupBy != "auto" {
			pt.Group = &PointGroup{
				Key:    groupKeyFor(it, groupBy),
				Index:  [3]uint32{uint32(col), uint32(row), 0},
				Offset: [3]float32{0, 0, 0},
			}
		}
		points = append(points, pt)
	}
	return points
}

func projectSphere(items []store.Item, spacing float32, mediaDir, spatialPrefix string, withKeys bool) []ProjectionPoint {
	n := len(items)
	if n == 0 {
		return nil
	}
	// Scale radius so ~1x1 billboards sit cleanly around the sphere surface.
	radius := max(float32(2.0), float32(math.Sqrt(float64(n)/(4.0*math.Pi)))*spacing*1.5)
	goldenAngle := math.Pi * (3.0 - math.Sqrt(5.0))

	points := make([]ProjectionPoint, 0, n)
	for i, it := range items {
		var x, y, z float32
		if n == 1 {
			x, y, z = 0, 0, 0
		} else {
			yy := 1.0 - (2.0*float64(i))/float64(n-1)
			r := math.Sqrt(max(0.0, 1.0-yy*yy))
			theta := goldenAngle * float64(i)
			x = float32(math.Cos(theta)*r) * radius
			y = float32(yy) * radius
			z = float32(math.Sin(theta)*r) * radius
		}
		pt, ok := makePoint(it, [3]float32{x, y, z}, [3]*string{new(it.CreatorName), new(it.Platform), new(primaryCategory(it))}, mediaDir, spatialPrefix, withKeys)
		if !ok {
			continue
		}
		points = append(points, pt)
	}
	return points
}

func makePoint(it store.Item, pos [3]float32, labels [3]*string, mediaDir, spatialPrefix string, withKeys bool) (ProjectionPoint, bool) {
	if it.LibraryPath == "" {
		return ProjectionPoint{}, false
	}
	mappedPath, err := media.MapSpatialPath(mediaDir, spatialPrefix, it.LibraryPath)
	if err != nil {
		return ProjectionPoint{}, false
	}
	wireMediaType := "image"
	if it.MediaType == store.MediaVideo || it.MediaType == store.MediaShort {
		wireMediaType = "video"
	}

	var w, h *uint32
	if it.Width > 0 {
		v := uint32(it.Width)
		w = &v
	}
	if it.Height > 0 {
		v := uint32(it.Height)
		h = &v
	}
	var dur *float32
	if it.DurationSeconds > 0 {
		v := float32(it.DurationSeconds)
		dur = &v
	}

	pt := ProjectionPoint{
		ImageID:          uint64(it.ID),
		Path:             mappedPath,
		Position:         pos,
		Width:            w,
		Height:           h,
		MediaType:        wireMediaType,
		DurationSeconds:  dur,
		CoordinateLabels: labels,
	}
	if withKeys {
		pt.PointKey = fmt.Sprintf("item-%d", it.ID)
	}
	return pt, true
}

func packBlockOffset(idx, total int, spacing float32) (float32, float32, float32) {
	if total <= 1 {
		return 0, 0, 0
	}
	cols := max(1, int(math.Ceil(math.Sqrt(float64(total)))))
	rows := (total + cols - 1) / cols
	col := idx % cols
	row := idx / cols
	ox := (float32(col) - float32(cols-1)/2.0) * spacing
	oy := (float32(rows-1)/2.0 - float32(row)) * spacing
	return ox, oy, 0
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func buildFlatGroup(it store.Item, groupBy string, rank int, spacing float32, creatorIdx, catIdx map[string]int) *PointGroup {
	return &PointGroup{
		Key:    groupKeyFor(it, groupBy),
		Index:  [3]uint32{uint32(creatorIdx[it.CreatorName]), 0, uint32(catIdx[primaryCategory(it)])},
		Offset: [3]float32{0, float32(rank) * spacing, 0},
	}
}

func groupKeyFor(it store.Item, groupBy string) string {
	switch groupBy {
	case "creator":
		return it.CreatorName
	case "category":
		return primaryCategory(it)
	case "platform":
		return it.Platform
	case "month":
		d := itemDateLabel(it)
		if len(d) >= 7 {
			return d[:7]
		}
		return "undated"
	default:
		return it.CreatorName
	}
}

func buildWidgets(ctrl Controls, creators []store.Creator, categories []store.Category) []ControlWidget {
	tTrue := true
	tFalse := false
	minSpacing := 1.0
	maxSpacing := 4.0
	stepSpacing := 0.25

	creatorOpts := []ControlOption{{Value: "all", Label: "All creators"}}
	for _, c := range creators {
		detail := fmt.Sprintf("%d approved", c.ApprovedCount)
		creatorOpts = append(creatorOpts, ControlOption{Value: c.Slug, Label: c.Name, Detail: &detail})
	}
	catOpts := []ControlOption{{Value: "all", Label: "All categories"}}
	for _, c := range categories {
		detail := fmt.Sprintf("%d", c.ApprovedCount)
		catOpts = append(catOpts, ControlOption{Value: c.Slug, Label: c.Name, Detail: &detail})
	}

	creatorVal := ctrl.Creator
	if creatorVal == "" {
		creatorVal = "all"
	}
	platformVal := ctrl.Platform
	if platformVal == "" {
		platformVal = "all"
	}
	mediaVal := ctrl.MediaType
	if mediaVal == "" {
		mediaVal = "all"
	}
	catVal := ctrl.Category
	if catVal == "" {
		catVal = "all"
	}

	return []ControlWidget{
		{
			Kind:    "select",
			ID:      "layout",
			Label:   "Layout",
			Value:   ctrl.Layout,
			Submits: &tTrue,
			Options: []ControlOption{
				{Value: layoutFolders, Label: "Folders (Creator / Platform / Type)"},
				{Value: layoutTimeline, Label: "Creator x Timeline"},
				{Value: layoutGrid, Label: "Flat Wall Grid"},
				{Value: layoutSphere, Label: "Sphere"},
			},
		},
		{
			Kind:    "select",
			ID:      "group_by",
			Label:   "Folders",
			Value:   ctrl.GroupBy,
			Submits: &tTrue,
			Options: []ControlOption{
				{Value: "auto", Label: "Automatic"},
				{Value: "creator", Label: "By creator"},
				{Value: "category", Label: "By category"},
				{Value: "platform", Label: "By platform"},
				{Value: "month", Label: "By month"},
				{Value: "none", Label: "Expanded (no folders)"},
			},
		},
		{
			Kind:        "group",
			ID:          "filters",
			Label:       "Filters",
			Collapsible: true,
			Children: []ControlWidget{
				{
					Kind:    "select",
					ID:      "creator",
					Label:   "Creator",
					Value:   creatorVal,
					Submits: &tTrue,
					Options: creatorOpts,
				},
				{
					Kind:    "select",
					ID:      "platform",
					Label:   "Platform",
					Value:   platformVal,
					Submits: &tTrue,
					Options: []ControlOption{
						{Value: "all", Label: "All platforms"},
						{Value: store.PlatformYouTube, Label: "YouTube"},
						{Value: store.PlatformTwitter, Label: "Twitter / X"},
						{Value: store.PlatformInstagram, Label: "Instagram"},
						{Value: store.PlatformGeneric, Label: "Generic"},
					},
				},
				{
					Kind:    "select",
					ID:      "media_type",
					Label:   "Type",
					Value:   mediaVal,
					Submits: &tTrue,
					Options: []ControlOption{
						{Value: "all", Label: "All media"},
						{Value: store.MediaVideo, Label: "Videos"},
						{Value: store.MediaShort, Label: "Shorts"},
						{Value: store.MediaImage, Label: "Images"},
					},
				},
				{
					Kind:    "select",
					ID:      "category",
					Label:   "Category",
					Value:   catVal,
					Submits: &tTrue,
					Options: catOpts,
				},
				{
					Kind:    "text",
					ID:      "search",
					Label:   "Search",
					Value:   ctrl.Search,
					Submits: &tFalse,
				},
				{
					Kind:    "button",
					ID:      "apply_search",
					Label:   "Apply search",
					Submits: &tTrue,
				},
			},
		},
		{
			Kind:    "slider",
			ID:      "spacing",
			Label:   "Spacing",
			Value:   ctrl.Spacing,
			Minimum: &minSpacing,
			Maximum: &maxSpacing,
			Step:    &stepSpacing,
			Submits: &tTrue,
		},
		{
			Kind:    "button",
			ID:      "refresh",
			Label:   "Reload catalog",
			Submits: &tTrue,
		},
	}
}

// hashWidgetSchema hashes only the widget structure and option values so panel
// revision stays stable across value-only changes (preventing UI flicker).
func hashWidgetSchema(widgets []ControlWidget) uint64 {
	h := fnv.New64a()
	var walk func([]ControlWidget)
	walk = func(ws []ControlWidget) {
		for _, w := range ws {
			_, _ = h.Write([]byte(w.Kind))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(w.ID))
			_, _ = h.Write([]byte{0})
			for _, opt := range w.Options {
				_, _ = h.Write([]byte(opt.Value))
				_, _ = h.Write([]byte{1})
				_, _ = h.Write([]byte(opt.Label))
				_, _ = h.Write([]byte{2})
			}
			walk(w.Children)
		}
	}
	walk(widgets)
	return h.Sum64()
}

func primaryCategory(it store.Item) string {
	if len(it.Categories) > 0 {
		return it.Categories[0].Name
	}
	return "Uncategorized"
}

func itemDateLabel(it store.Item) string {
	if len(it.PublishedAt) >= 10 {
		return it.PublishedAt[:10]
	}
	if len(it.FetchedAt) >= 10 {
		return it.FetchedAt[:10]
	}
	return "undated"
}

func uniqueSorted(items []store.Item, fn func(store.Item) string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, it := range items {
		k := fn(it)
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func indexMap(keys []string) map[string]int {
	m := make(map[string]int, len(keys))
	for i, k := range keys {
		m[k] = i
	}
	return m
}

func layoutTitle(l string) string {
	switch l {
	case layoutTimeline:
		return "Timeline"
	case layoutGrid:
		return "Grid"
	case layoutSphere:
		return "Sphere"
	default:
		return "Folders"
	}
}

func asString(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch t := v.(type) {
	case string:
		return t, true
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), true
	case bool:
		return strconv.FormatBool(t), true
	default:
		return "", false
	}
}

func asFloat(v any) (float64, bool) {
	if v == nil {
		return 0, false
	}
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
