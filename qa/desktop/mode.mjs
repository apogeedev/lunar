import { scenarios } from "./scenarios.mjs";

// The capability is local to this process. Each child must validate its own arguments.
export const interactiveFlag = "--interactive";
const interactive = Symbol("interactive desktop invocation");
const hidden = Symbol("hidden desktop invocation");

export function invalidArguments(detail = "invalid arguments or conflicting modes") {
  console.error(`qa/desktop: not run: ${detail}. See qa/desktop/README.md.`);
  process.exit(2);
}

export function desktopInvocation(options = [], { browserOnly = false } = {}) {
  const args = process.argv.slice(2);
  const flags = args.filter((arg) => arg === interactiveFlag);
  const rest = args.filter((arg) => arg !== interactiveFlag);
  const [option] = rest;
  if (flags.length > 1 || rest.length > 1 || (rest.length && !options.includes(option))
      || (browserOnly && flags.length && !option)) invalidArguments();
  if (browserOnly && !option) return { option, mode: undefined };
  if (!flags.length) invalidArguments("foreground fixtures require explicit operator opt-in (--interactive)");
  return { option, mode: interactive };
}

export function scenarioInvocation(script) {
  const candidates = scenarios.filter((scenario) => scenario.script === script);
  const args = process.argv.slice(2);
  const option = args.find((arg) => arg !== interactiveFlag);
  const scenario = candidates.find((candidate) => candidate.option === option);
  if (!scenario) invalidArguments();
  if (scenario.mode === "interactive") {
    return desktopInvocation(candidates.map((candidate) => candidate.option).filter(Boolean));
  }
  if (args.length !== Number(Boolean(option))) invalidArguments();
  return { option, mode: hidden };
}

export function isHidden(mode) { return mode === hidden; }

export function requireInteractive(mode) {
  if (mode !== interactive) throw new Error("qa/desktop: foreground operation requires explicit operator opt-in (--interactive)");
}
