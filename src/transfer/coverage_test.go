package transfer

import (
	"reflect"
	"testing"

	"xget/src/transfer/internal/segment"
)

// stateWith returns an even split of totalSize into count segments with the
// given Written counters; a counter equal to the segment size marks it Done.
func stateWith(totalSize int64, written ...int64) *segment.State {
	state := segment.NewState(totalSize, len(written))

	for i, count := range written {
		state.Segments[i].Written = count
		state.Segments[i].Done = count == state.Segments[i].Size()
	}

	return state
}

func TestCoverageOfState(t *testing.T) {
	tests := []struct {
		name     string
		state    *segment.State
		fileSize int64
		want     coverage
	}{
		{
			name:     "nothing written",
			state:    stateWith(100, 0, 0),
			fileSize: 100,
			want:     nil,
		},
		{
			name:     "partial segments",
			state:    stateWith(100, 10, 20),
			fileSize: 100,
			want:     coverage{{start: 0, end: 10}, {start: 50, end: 70}},
		},
		{
			name:     "adjacent done segments merge",
			state:    stateWith(100, 25, 25, 5, 0),
			fileSize: 100,
			want:     coverage{{start: 0, end: 55}},
		},
		{
			name: "done counts in full whatever Written says",
			state: func() *segment.State {
				state := stateWith(100, 0, 0)
				state.Segments[1].Done = true

				return state
			}(),
			fileSize: 100,
			want:     coverage{{start: 50, end: 100}},
		},
		{
			name:     "corrupt counters cover nothing",
			state:    stateWith(100, -5, 60),
			fileSize: 100,
			want:     nil,
		},
		{
			name:     "clipped to the file on disk",
			state:    stateWith(100, 50, 30),
			fileSize: 60,
			want:     coverage{{start: 0, end: 60}},
		},
		{
			name:     "missing file covers nothing",
			state:    stateWith(100, 50, 50),
			fileSize: 0,
			want:     nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := coverageOfState(test.state, test.fileSize)
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("coverageOfState() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestCoveragePrefix(t *testing.T) {
	tests := []struct {
		name   string
		ranges coverage
		want   int64
	}{
		{name: "empty", ranges: nil, want: 0},
		{name: "single-stream file", ranges: coverageOfPrefix(40), want: 40},
		{name: "gap at the start", ranges: coverage{{start: 10, end: 50}}, want: 0},
		{name: "later ranges are lost", ranges: coverage{{start: 0, end: 10}, {start: 50, end: 100}}, want: 10},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.ranges.prefix()
			if got != test.want {
				t.Errorf("prefix() = %d, want %d", got, test.want)
			}
		})
	}
}

func TestCoverageToState(t *testing.T) {
	tests := []struct {
		name   string
		ranges coverage
		count  int
		want   *segment.State
	}{
		{
			name:   "empty gives a fresh layout",
			ranges: nil,
			count:  4,
			want:   stateWith(100, 0, 0, 0, 0),
		},
		{
			name:   "single-stream prefix seeds leading segments",
			ranges: coverageOfPrefix(60),
			count:  4,
			want:   stateWith(100, 25, 25, 10, 0),
		},
		{
			name:   "same layout round-trips",
			ranges: coverageOfState(stateWith(100, 25, 3, 0, 25), 100),
			count:  4,
			want:   stateWith(100, 25, 3, 0, 25),
		},
		{
			name:   "fewer segments keep what runs from each start",
			ranges: coverageOfState(stateWith(100, 25, 3, 25, 25), 100),
			count:  2,
			want:   stateWith(100, 28, 50),
		},
		{
			name:   "more segments split done ranges",
			ranges: coverageOfState(stateWith(100, 50, 10), 100),
			count:  4,
			want:   stateWith(100, 25, 25, 10, 0),
		},
		{
			name:   "fully covered",
			ranges: coverageOfPrefix(100),
			count:  3,
			want:   stateWith(100, 33, 33, 34),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := test.ranges.toState(100, test.count)
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("toState() = %+v, want %+v", got, test.want)
			}
		})
	}
}
