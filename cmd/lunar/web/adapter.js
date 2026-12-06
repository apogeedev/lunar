// Board API client. loadBoard() resolves to the board read contract:
//   { columns: [{ key, name, count }], lanes: [{ slug, name, cells }], cardCount }
// where cells has one { column, count, cards: [{ id, title }] } per column and
// the lane with an empty slug is Unassigned.

// Failed requests throw an Error whose code is the server's error code, if any.
async function request(path, options) {
  const response = await fetch(path, options);
  if (response.ok) return response;
  const error = new Error(`${path}: ${response.status}`);
  error.code = (await response.json().catch(() => ({}))).error;
  throw error;
}

export async function loadBoard() {
  return (await request("/api/board")).json();
}

export async function createProject(name) {
  const response = await request("/api/projects", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ name }),
  });
  return response.json();
}

export async function deleteProject(slug) {
  await request(`/api/projects/${encodeURIComponent(slug)}`, { method: "DELETE" });
}

export async function createCard(project, prompt) {
  const response = await request("/api/cards", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, prompt }),
  });
  return response.json();
}

// Sets the card's project (empty for Unassigned) and column together.
export async function moveCard(id, project, column) {
  await request(`/api/cards/${encodeURIComponent(id)}/move`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ project, column }),
  });
}

// Resolves to a card with its projectName and columnName.
export async function loadCard(id) {
  return (await request(`/api/cards/${encodeURIComponent(id)}`)).json();
}

export async function archiveCard(id) {
  await request(`/api/cards/${encodeURIComponent(id)}/archive`, { method: "POST" });
}

// Runtime status for Settings; resolves to { runtimes: [...] }.
export async function loadRuntimes() {
  return (await request("/api/runtimes")).json();
}

// The typed action interface Settings calls. Each action takes a runtime id and
// resolves when it is done, after which Settings checks again. The live
// implementations arrive with the actions milestone; until then they refuse.
//   install is a link, not an action.
//   { update(id), login(id), cancelLogin(id), retryModels(id) }
function unavailable() {
  const error = new Error("not available");
  error.code = "unavailable";
  return Promise.reject(error);
}

export const runtimeActions = {
  update: unavailable,
  login: unavailable,
  cancelLogin: () => Promise.resolve(),
  retryModels: unavailable,
};

export const liveRuntimes = { load: loadRuntimes, actions: runtimeActions };
