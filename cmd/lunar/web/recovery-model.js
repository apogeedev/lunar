export const FALLBACK_NOTICE = "This conversation couldn’t be resumed natively, so Lunar resumed it from the transcript.";

export function fallbackNotice(run) {
  return run.lineage?.automaticFallback ? FALLBACK_NOTICE : "";
}

// Live rows take precedence even while a replacement is still starting.
export function agentRows(live, interrupted) {
  const held = new Set(live.map((run) => run.cardId));
  return live.concat(interrupted.filter((run) => {
    if (held.has(run.cardId)) return false;
    held.add(run.cardId);
    return true;
  }));
}

export function isInterrupted(run, interrupted) {
  return Boolean(run && interrupted.some((entry) => entry.id === run.id && entry.cardId === run.cardId));
}

export function keepRecoveryKey(error) {
  if (error.code === "transcript_unsettled") return true;
  if (error.run?.state === "ended") return false;
  return !error.status || error.status >= 500;
}
