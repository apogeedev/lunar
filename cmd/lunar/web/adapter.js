// Fixture adapter. Storage replaces this module; the renderer only relies on
// loadBoard() resolving to:
//   { projects: [{ slug, label, cards: [{ id, title, stage }] }] }
// with projects in display order, only visible (unarchived) cards, and stage
// one of "draft", "in_progress", "in_review" or "done".
//
// Open /?fixture=empty to see the empty board.

const card = (id, stage, title) => ({ id, stage, title });

const populated = {
  projects: [
    { slug: "atlas", label: "Atlas", cards: [
      card("LN-101", "draft", "Sketch keyboard shortcuts"),
      card("LN-102", "draft", "Map empty states"),
      card("LN-103", "in_progress", "Build the command menu"),
      card("LN-104", "in_review", "Check focus indicators"),
      card("LN-105", "done", "Align button spacing"),
    ] },
    { slug: "estuary", label: "Estuary", cards: [
      card("LN-106", "draft", "Plan index refresh"),
      card("LN-107", "in_progress", "Index sample assets"),
      card("LN-108", "in_progress", "Cache recent results"),
      card("LN-109", "done", "Document the data format"),
    ] },
    { slug: "solstice", label: "Solstice", cards: [
      card("LN-110", "in_progress", "Tune contrast levels"),
      card("LN-111", "in_review", "Review type scale"),
      card("LN-112", "done", "Export color tokens"),
    ] },
  ],
};

export async function loadBoard() {
  const name = new URLSearchParams(location.search).get("fixture");
  return name === "empty" ? { projects: [] } : populated;
}
