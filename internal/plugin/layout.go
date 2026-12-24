package plugin

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"

	sp "github.com/poipoi300/Mixed-Media-Spatial-Renderer/viewer/sdk/go"
)

const (
	layoutID = "sift"

	// facetPlace is the place of an item that the panel's page wants in front.
	facetPlace = "sift.place"

	statusLibrary     = "Library"
	statusRejected    = "Rejected"
	statusDownloading = "Downloading"

	// axisWall names the upward axis, by which the panel knows this layout.
	axisWall = "To decide"

	// A wall is this much wider than high, which leaves room for the panel.
	wallShape = 1.5
	minShelf  = 4
)

// arrange places items for the layout "sift". What needs a decision is a wall
// of single items: those that the panel's page wants to see, or else the
// review queue. Everything else is on a shelf below it, in one closed folder
// per creator and kind of media. Both stand diagonally, to face the viewer's
// camera as it starts.
func (p *Plugin) arrange(_ context.Context, _ *sp.Context, in *sp.LayoutProjectParams) (*sp.LayoutProjectResult, error) {
	columns := make(map[string][]string)
	for _, key := range []string{facetPlace, "sift.status", "sift.creator", "sift.platform", "sift.type"} {
		values, err := textColumn(in, key)
		if err != nil {
			return nil, err
		}
		columns[key] = values
	}
	items := make([]placed, len(in.ItemIDs))
	for i, id := range in.ItemIDs {
		items[i] = placed{
			id: id, place: columns[facetPlace][i], status: columns["sift.status"][i], creator: columns["sift.creator"][i],
			kind: strings.TrimSpace(columns["sift.platform"][i] + " " + columns["sift.type"][i]),
		}
	}
	points := arrangement(items)
	from := min(max(in.Offset, 0), len(points))
	to := len(points)
	if in.Limit > 0 {
		to = min(from+in.Limit, len(points))
	}
	return &sp.LayoutProjectResult{
		FrameID: layoutID, AxisLabels: [3]*string{nil, new(axisWall), nil},
		AxisPoleLabels: &[3]*[2]string{nil, {statusLibrary, axisWall}, nil}, Points: points[from:to], ScoreAxis: "unsupported", Summary: plural(len(points), "item"),
	}, nil
}

// textColumn returns a facet's text for every item, "" where it has none.
func textColumn(in *sp.LayoutProjectParams, key string) ([]string, error) {
	out := make([]string, len(in.ItemIDs))
	if _, ok := in.Column(key); !ok {
		return out, nil
	}
	values, err := in.CategoricalColumn(key)
	if err != nil {
		return nil, err
	}
	for i, value := range values[:min(len(values), len(out))] {
		if value != nil {
			out[i] = *value
		}
	}
	return out, nil
}

// placed is what the layout knows about an item. All but id are empty for
// items from other sources.
type placed struct {
	id                           uint64
	place, status, creator, kind string
}

// waits reports whether the item is in the review queue.
func (p placed) waits() bool {
	return !slices.Contains([]string{"", statusLibrary, statusRejected, statusDownloading}, p.status)
}

func (p placed) folder() [2]string {
	switch {
	case p.status == "":
		return [2]string{"Other sources", ""}
	case p.status == statusLibrary:
		return [2]string{p.creator, p.kind}
	default:
		return [2]string{p.creator, p.kind + ", " + p.status}
	}
}

func arrangement(items []placed) []sp.LayoutPointOutput {
	var wall, rest []placed
	inFront := func(p placed) bool { return p.place != "" }
	if !slices.ContainsFunc(items, inFront) {
		inFront = placed.waits
	}
	for _, item := range items {
		if inFront(item) {
			wall = append(wall, item)
		} else {
			rest = append(rest, item)
		}
	}
	slices.SortStableFunc(wall, func(a, b placed) int {
		x, _ := strconv.Atoi(a.place)
		y, _ := strconv.Atoi(b.place)
		return cmp.Compare(x, y)
	})

	folders := make(map[[2]string][]placed)
	for _, item := range rest {
		folders[item.folder()] = append(folders[item.folder()], item)
	}
	names := make([][2]string, 0, len(folders))
	for name := range folders {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })

	// Neighbors are a diagonal apart from side to side.
	wallWidth, wallRows := wallSize(len(wall))
	shelfWidth := min(max(wallWidth, minShelf), len(names))
	shelfRows := rows(len(names), shelfWidth)
	// An open folder pushes aside what comes after it on every axis. The wall
	// comes first from side to side, so the shelf can only lift it.
	slot := func(from, width, column, row int) [3]uint32 {
		return [3]uint32{uint32(from + column), uint32(row), uint32(from + width - 1 - column)}
	}

	points := make([]sp.LayoutPointOutput, 0, len(items))
	for i, item := range wall {
		index := slot(0, wallWidth, i%wallWidth, shelfRows+wallRows-i/wallWidth)
		points = append(points, point(item, "sift front "+strconv.FormatUint(item.id, 10), index, [3]float32{}))
	}
	for i, name := range names {
		index := slot(wallWidth, shelfWidth, i%shelfWidth, shelfRows-1-i/shelfWidth)
		side := int(math.Ceil(math.Cbrt(float64(len(folders[name])))))
		for n, item := range folders[name] {
			points = append(points, point(item, "sift "+strings.Join(name[:], " / "), index, cell(n, side, len(folders[name]))))
		}
	}
	return points
}

// wallSize is how many columns and rows a wall of n items has.
func wallSize(n int) (width, height int) {
	width = int(math.Ceil(math.Sqrt(float64(n) * wallShape / math.Sqrt2)))
	return width, rows(n, width)
}

// wallLook is the look of a widget that shows a wall of n items.
func wallLook(n int) [4]float32 {
	width, height := wallSize(n)
	middle := float32(min(n, width)-1) / 2
	across := float32(width-1)*math.Sqrt2 + 1
	return [4]float32{middle, float32(height-1) / 2, float32(width-1) - middle, max(float32(height), across/wallShape) / 2}
}

func rows(n, width int) int {
	if n == 0 {
		return 0
	}
	return (n + width - 1) / width
}

// cell is where an item is in its folder of n when the user opens it, from the
// middle of a block with side items in each row.
func cell(slot, side, n int) [3]float32 {
	at := [3]int{slot % side, slot / side % side, slot / (side * side)}
	size := [3]int{min(side, n), min(side, rows(n, side)), rows(n, side*side)}
	var out [3]float32
	for axis := range out {
		out[axis] = float32(at[axis]) - float32(size[axis]-1)/2
	}
	return out
}

func point(item placed, group string, index [3]uint32, offset [3]float32) sp.LayoutPointOutput {
	out := sp.LayoutPointOutput{ItemID: item.id, Group: &sp.PointGroup{Key: group, Index: index, Offset: offset}}
	for axis := range out.Position {
		out.Position[axis] = float32(index[axis]) + offset[axis]
	}
	for i, label := range []string{item.creator, item.kind, item.status} {
		if label != "" {
			out.CoordinateLabels[i] = &label
		}
	}
	return out
}
