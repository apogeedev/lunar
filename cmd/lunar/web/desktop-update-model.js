const dismissalKey = "lunar.desktop-update.dismissed-at";
const dismissalDuration = 72 * 60 * 60 * 1000;

// One timestamp covers all profiles and versions. A failed write keeps the
// notice dismissed for the rest of the page's lifetime.
export function updateDismissal(storage, now = Date.now) {
  let dismissedHere = false;
  let writeFailed = false;
  return {
    isDismissed() {
      if (writeFailed) return true;
      try {
        const saved = storage().getItem(dismissalKey);
        const timestamp = Number(saved);
        const age = now() - timestamp;
        return Number.isSafeInteger(timestamp) && timestamp >= 0 && String(timestamp) === saved
          && age >= 0 && age < dismissalDuration;
      } catch {
        return dismissedHere;
      }
    },
    dismiss() {
      dismissedHere = true;
      try {
        storage().setItem(dismissalKey, String(now()));
      } catch {
        writeFailed = true;
      }
    },
  };
}
