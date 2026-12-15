package adapters

import (
	"fmt"
	"math"
)

const (
	dsPatchSize      = 14
	dsDownsample     = 3
	dsMaxImageTokens = 1024
	dsMinPixels      = 544 * 544
	dsCellSize       = dsPatchSize * dsDownsample
)

// ImageDimensions represents positive pixel width and height.
type ImageDimensions struct {
	Width  int
	Height int
}

type dsGridResize struct {
	gridHeight int
	gridWidth  int
	bestHeight int
	bestWidth  int
	numTokens  int
}

func dsCeilDiv(v, d int) int {
	return (v + d - 1) / d
}

func dsGridTokens(gridH, gridW int) int {
	return gridH*(gridW+1) + 2
}

func dsGridCells(paddedLen int) int {
	return dsCeilDiv(paddedLen/dsPatchSize, dsDownsample)
}

func dsLongEdgeDimensions(width, height, targetLongEdge int) ImageDimensions {
	if width <= 0 || height <= 0 || targetLongEdge <= 0 {
		return ImageDimensions{Width: width, Height: height}
	}
	longEdge := max(width, height)
	if longEdge <= targetLongEdge {
		return ImageDimensions{Width: width, Height: height}
	}
	scale := float64(targetLongEdge) / float64(longEdge)
	w := max(1, int(math.Round(float64(width)*scale)))
	h := max(1, int(math.Round(float64(height)*scale)))
	return ImageDimensions{Width: w, Height: h}
}

func dsSolveResizeRatio(height, width, budget int) dsGridResize {
	aspect := float64(height) / float64(width)
	idealGridWidth := math.Sqrt(float64(budget-2)/aspect+0.25) - 0.5
	idealGridHeight := idealGridWidth * aspect
	var bestH, bestW int
	switch {
	case idealGridWidth < 1:
		solvedGridW := 1
		solvedGridH := (budget - 2) / (solvedGridW + 1)
		bestW = solvedGridW * dsCellSize
		bestH = solvedGridH * dsCellSize
	case idealGridHeight < 1:
		solvedGridH := 1
		solvedGridW := (budget-2)/solvedGridH - 1
		bestW = solvedGridW * dsCellSize
		bestH = solvedGridH * dsCellSize
	default:
		solvedGridW := int(math.Trunc(idealGridWidth))
		solvedGridH := int(math.Trunc(idealGridHeight))
		scale := math.Min(float64(solvedGridW*dsCellSize)/float64(width), float64(solvedGridH*dsCellSize)/float64(height))
		bestW = int(math.Trunc(float64(width)*scale/float64(dsPatchSize))) * dsPatchSize
		bestH = int(math.Trunc(float64(height)*scale/float64(dsPatchSize))) * dsPatchSize
	}
	gh := dsGridCells(bestH)
	gw := dsGridCells(bestW)
	return dsGridResize{
		gridHeight: gh,
		gridWidth:  gw,
		bestHeight: bestH,
		bestWidth:  bestW,
		numTokens:  dsGridTokens(gh, gw),
	}
}

func dsSafeResize(height, width, paddedH, paddedW int) dsGridResize {
	gh := dsGridCells(paddedH)
	gw := dsGridCells(paddedW)
	direct := dsGridResize{
		gridHeight: gh,
		gridWidth:  gw,
		bestHeight: paddedH,
		bestWidth:  paddedW,
		numTokens:  dsGridTokens(gh, gw),
	}
	if direct.numTokens <= dsMaxImageTokens {
		return direct
	}
	return dsSolveResizeRatio(height, width, dsMaxImageTokens)
}

func dsResizeOnce(width, height int) dsGridResize {
	scaledW := width
	scaledH := height
	pixels := scaledW * scaledH
	if pixels < dsMinPixels && pixels > 0 {
		scale := math.Sqrt(float64(dsMinPixels) / float64(pixels))
		scaledW = int(math.Trunc(float64(scaledW) * scale))
		scaledH = int(math.Trunc(float64(scaledH) * scale))
	}
	paddedW := dsCeilDiv(scaledW, dsPatchSize) * dsPatchSize
	paddedH := dsCeilDiv(scaledH, dsPatchSize) * dsPatchSize
	return dsSafeResize(scaledH, scaledW, paddedH, paddedW)
}

// DeepSeekRequestImageDimensions returns the request dimensions sent so the
// DeepSeek provider retains the whole image within the 1024-token grid budget.
// Small images are never upscaled prior to upload.
// Ported from DeepSeek-Harness dsh-llm-deepseek/image-tokens.
func DeepSeekRequestImageDimensions(width, height int) ImageDimensions {
	if width <= 0 || height <= 0 {
		return ImageDimensions{Width: width, Height: height}
	}
	paddedW := dsCeilDiv(width, dsPatchSize) * dsPatchSize
	paddedH := dsCeilDiv(height, dsPatchSize) * dsPatchSize
	if dsGridTokens(dsGridCells(paddedH), dsGridCells(paddedW)) <= dsMaxImageTokens {
		return ImageDimensions{Width: width, Height: height}
	}
	solved := dsSolveResizeRatio(height, width, dsMaxImageTokens)
	targetLong := solved.bestHeight
	if width >= height {
		targetLong = solved.bestWidth
	}
	return dsLongEdgeDimensions(width, height, targetLong)
}

// DeepSeekImageTokens computes the exact v41 vision-token price (capped at 1024)
// charged by DeepSeek for an image of the given positive pixel dimensions.
func DeepSeekImageTokens(width, height int) (int, error) {
	if width <= 0 || height <= 0 {
		return 0, fmt.Errorf("deepseek image tokens: dimensions must be positive (got %dx%d)", width, height)
	}
	cur := dsResizeOnce(width, height)
	for range 9 {
		next := dsResizeOnce(cur.bestWidth, cur.bestHeight)
		if next == cur {
			if cur.numTokens > dsMaxImageTokens {
				return 0, fmt.Errorf("deepseek image tokens: grid exceeded budget (%d)", cur.numTokens)
			}
			return cur.numTokens, nil
		}
		cur = next
	}
	return 0, fmt.Errorf("deepseek image tokens: resize did not converge for %dx%d", width, height)
}
