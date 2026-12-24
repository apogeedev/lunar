// Foreground permission belongs to this invocation. Pass the returned mode
// explicitly to Desktop; child processes need their own command-line flag.
export const interactiveFlag = "--interactive";
const interactive = Symbol("interactive desktop invocation");

export function desktopInvocation(options = [], { browserOnly = false } = {}) {
  const args = process.argv.slice(2);
  const flags = args.filter((arg) => arg === interactiveFlag);
  const rest = args.filter((arg) => arg !== interactiveFlag);
  const [option] = rest;
  if (flags.length > 1 || rest.length > 1 || (rest.length && !options.includes(option))
      || (browserOnly && flags.length && !option)) {
    console.error("qa/desktop: not run: invalid arguments or conflicting modes. See qa/desktop/README.md.");
    process.exit(2);
  }
  if (browserOnly && !option) return { option, mode: undefined };
  if (!flags.length) {
    console.error("qa/desktop: not run: background Mac QA is unavailable. Foreground fixtures require explicit operator opt-in (--interactive).");
    process.exit(2);
  }
  return { option, mode: interactive };
}

export function requireInteractive(mode) {
  if (mode !== interactive) throw new Error("qa/desktop: foreground operation requires explicit operator opt-in (--interactive)");
}
