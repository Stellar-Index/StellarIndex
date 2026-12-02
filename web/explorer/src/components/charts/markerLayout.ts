/** A chart annotation with its x pixel on the time axis (null when off the plotted range). */
export type MarkerInput = {
  time: number;
  label: string;
  short?: string;
  x: number | null;
};

export type PlacedMarker = {
  key: string;
  /** Pixel of the vertical rule. */
  x: number;
  text: string;
  title: string;
  /** Left edge and width of the label chip. */
  left: number;
  width: number;
  /** Label row from the top; -1 when no row has room and only the rule is drawn. */
  row: number;
};

export const MARKER_ROW_HEIGHT = 16;
const ROWS = 2;
const CHAR_WIDTH = 6.1;
const CHIP_PADDING = 10;
const GAP = 4;

/**
 * Places one label per marker in the first row where it clears its
 * neighbours, keeping every label inside the pane. A marker that fits
 * no row keeps its rule and loses its label.
 */
export function layoutMarkers(
  items: MarkerInput[],
  paneWidth: number,
): PlacedMarker[] {
  const rowEnd: number[] = Array.from({ length: ROWS }, () => -Infinity);
  return items
    .flatMap((m) =>
      m.x != null && m.x >= 0 && m.x <= paneWidth ? [{ ...m, x: m.x }] : [],
    )
    .sort((a, b) => a.x - b.x)
    .map((m) => {
      const text = m.short ?? m.label;
      const width = Math.ceil(text.length * CHAR_WIDTH + CHIP_PADDING);
      const left = Math.round(
        Math.min(Math.max(m.x - width / 2, 0), Math.max(paneWidth - width, 0)),
      );
      const row = rowEnd.findIndex((end) => left >= end + GAP);
      if (row >= 0) rowEnd[row] = left + width;
      const day = new Date(m.time * 1000).toISOString().slice(0, 10);
      return {
        key: `${m.label}-${m.time}`,
        x: Math.round(m.x),
        text,
        title: `${m.label} · ${day}`,
        left,
        width,
        row,
      };
    });
}
