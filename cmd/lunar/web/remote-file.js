import { downloadRemoteFile, inspectRemoteFile, openSavedFile, pageSignal, readRemoteFile } from "./adapter.js";
import { button, dismissOutside, el } from "./dom.js";
import { linkedLine } from "./transcript.js";

const READ_ERRORS = {
  invalid: "That link isn’t a valid file path.",
  remote_unreachable: "The target is offline. Try again when it’s connected.",
  remote_machine_changed: "The SSH destination now points to a different machine.",
  remote_relay_unsupported: "The relay on this machine can’t read files.",
  file_read_unsupported: "The relay on this machine can’t read files.",
  file_not_allowed: "This path is unsafe or outside the authorized remote folders.",
  file_inaccessible: "The file can’t be read with the remote account’s permissions.",
  file_not_found: "That file doesn’t exist on the remote machine.",
  file_not_regular: "That path doesn’t name a regular file.",
  file_not_text: "That file isn’t UTF-8 text.",
  file_too_large: "That file is too large to view.",
  run_not_found: "The conversation for this link is no longer available.",
};

const DOWNLOAD_ERRORS = {
  ...READ_ERRORS,
  file_download_unsupported: "Update this machine’s relay to download files.",
  file_too_large: "Downloads are limited to 1 GiB.",
  file_changed: "The remote file changed. Check its details before downloading again.",
  downloads_full: "There isn’t enough space in Downloads.",
  downloads_denied: "Lunar doesn’t have permission to save in Downloads.",
  downloads_unavailable: "Lunar couldn’t save to the Downloads folder.",
  download_interrupted: "The download was interrupted. Try again when the target is connected.",
};

const NO_PREVIEW = ["file_not_text", "file_too_large", "file_not_allowed"];
const number = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
function fileSize(bytes) {
  if (bytes < 1024) return `${bytes} ${bytes === 1 ? "byte" : "bytes"}`;
  const unit = bytes < 1024 ** 2 ? 1 : bytes < 1024 ** 3 ? 2 : 3;
  return number.format(bytes / 1024 ** unit) + " " + ["KiB", "MiB", "GiB"][unit - 1];
}

// Lightweight lexical highlighting for common source files. Every token goes
// into a text node, including markup, and unknown formats stay plain text.
const cComments = /\/\/[^\n]*|\/\*[\s\S]*?(?:\*\/|$)/.source;
const hashComments = /#[^\n]*/.source;
const markupComments = /<!--[\s\S]*?(?:-->|$)/.source;
const languages = [
  [/\.(go|[cm]?[jt]sx?|java|[ch](pp|xx)?|cs|rs|swift|css)$/, cComments,
    "async await break case catch class const continue default defer else export false fn for func go if import in interface let match new nil null package pub range return select static struct super switch throw true try type typeof undefined use var void while yield"],
  [/\.(py|sh|bash|zsh|rb|ya?ml|toml)$/, hashComments,
    "and as assert break case class continue def do done elif else end except export False fi finally for from function if import in is lambda None not or pass raise return then True try while with yield"],
  [/\.json$/, "(?!)", "true false null"],
  [/\.(html?|xml|svg)$/, markupComments, ""],
];
const strings = /"(?:\\[^\n]|[^"\\\n])*(?:"|(?=\n|$))|'(?:\\[^\n]|[^'\\\n])*(?:'|(?=\n|$))|\x60(?:\\[\s\S]|[^\x60\\])*(?:\x60|$)/.source;

function sourceCode(path, text) {
  const code = el("code");
  const language = languages.find(([ext]) => ext.test(path.toLowerCase()));
  if (!language) {
    code.textContent = text;
    return code;
  }
  const [, comments, words] = language;
  const tags = comments === markupComments ? /<\/?[\w:-]+/.source : "(?!)";
  const tokens = new RegExp("(" + comments + ")|(" + strings + ")|(" + tags +
    ")|(\\b\\d+(?:\\.\\d+)?\\b)|(\\b[\\w$]+\\b)", "g");
  const keywords = new Set(words.split(" "));
  let start = 0;
  for (const match of text.matchAll(tokens)) {
    const [token, comment, string, tag, number] = match;
    const kind = comment ? "comment" : string ? "string" : tag || keywords.has(token) ? "keyword" : number ? "number" : null;
    if (!kind) continue;
    code.append(text.slice(start, match.index), el("span", { class: "source-" + kind }, token));
    start = match.index + token.length;
  }
  code.append(text.slice(start));
  return code;
}

export function showRemoteFile({ run, target, machine, restoreFocus, onClose }) {
  const lifetime = new AbortController();
  const { signal } = lifetime;
  const closeButton = button("Close", { autofocus: "" }, () => dialog.close());
  const pathLabel = el("p", { class: "remote-file-path mono" }, target);
  const status = el("p", { class: "remote-file-status", role: "status" }, "Reading file…");
  const source = el("div", { class: "remote-file-source", role: "region", "aria-label": "File contents", tabindex: "0", hidden: "" });
  const sizeLabel = el("p", { class: "remote-file-size" });
  const outside = el("p", { class: "remote-file-outside", hidden: "" }, "Outside this machine's registered folders");
  const downloadStatus = el("p", { class: "remote-file-status", role: "status" });
  const progress = el("progress", { "aria-label": "Download progress", hidden: "" });
  let file, details, previewError, inspectError, savedPath;

  function showPreviewError() {
    if (!previewError) return;
    status.textContent = details && NO_PREVIEW.includes(previewError.code)
      ? "No preview"
      : Object.hasOwn(READ_ERRORS, previewError.code) ? READ_ERRORS[previewError.code] : "Couldn’t read that file. Try again.";
  }

  function showInspectError() {
    if (!inspectError) return;
    const code = inspectError.code;
    downloadStatus.textContent = code === previewError?.code && code !== "file_too_large" ? ""
      : Object.hasOwn(DOWNLOAD_ERRORS, code) ? DOWNLOAD_ERRORS[code] : "Couldn’t check whether the file can be downloaded.";
  }

  async function inspect() {
    try {
      details = await inspectRemoteFile(target, run.id, signal);
      if (!dialog.open || signal.aborted) return;
      inspectError = null;
      pathLabel.textContent = details.path;
      sizeLabel.textContent = fileSize(details.size);
      outside.hidden = !details.outside;
      download.disabled = copyPath.disabled = false;
      showPreviewError();
    } catch (error) {
      if (!dialog.open || signal.aborted) return;
      inspectError = error;
      showInspectError();
    }
  }

  async function openSaved() {
    download.disabled = true;
    downloadStatus.textContent = "Saved to " + savedPath;
    try {
      await openSavedFile(savedPath);
    } catch (error) {
      if (!dialog.open || signal.aborted) return;
      if (error.code === "file_not_found") {
        savedPath = null;
        download.textContent = "Download";
        downloadStatus.textContent = "The saved copy is no longer in Downloads. You can download it again.";
      } else {
        downloadStatus.textContent = error.code === "open_unsupported"
          ? "Opening files is not supported on this system."
          : "Couldn’t open that file. Try again.";
      }
    } finally {
      if (dialog.open && !signal.aborted) download.disabled = false;
    }
  }

  const download = button("Download", { disabled: "" }, async (event) => {
    if (savedPath) {
      if (event.detail <= 1) await openSaved();
      return;
    }
    // Disabling Download can blur it. Restore focus only if it hasn't moved
    // to another control during the transfer.
    let restore = document.activeElement === download;
    const focusMoved = (event) => { if (event.target !== download) restore = false; };
    dialog.addEventListener("focusin", focusMoved);
    download.disabled = true;
    progress.hidden = false;
    progress.max = Math.max(1, details.size);
    progress.value = 0;
    downloadStatus.textContent = "Downloading…";
    try {
      const saved = await downloadRemoteFile(target, run.id, details.tag, signal, (received) => {
        if (!dialog.open || signal.aborted) return;
        progress.value = received;
        downloadStatus.textContent = `Downloading… ${fileSize(received)} of ${fileSize(details.size)}`;
      });
      if (!dialog.open || signal.aborted) return;
      savedPath = saved;
      download.textContent = "Open";
      downloadStatus.textContent = "Saved to " + savedPath;
    } catch (error) {
      if (!dialog.open || signal.aborted) return;
      downloadStatus.textContent = Object.hasOwn(DOWNLOAD_ERRORS, error.code)
        ? DOWNLOAD_ERRORS[error.code] : "The download was interrupted. Try again when the target is connected.";
      if (error.code === "file_changed") {
        details = null;
        sizeLabel.textContent = "";
        outside.hidden = true;
        copyPath.disabled = !file;
        await inspect();
      }
    } finally {
      dialog.removeEventListener("focusin", focusMoved);
      if (dialog.open && !signal.aborted) {
        progress.hidden = true;
        download.disabled = !details;
        if (savedPath && restore) download.focus();
      }
    }
  });
  async function copy(key, success, failure) {
    status.textContent = "";
    try {
      await navigator.clipboard.writeText(key === "path" ? (details ?? file).path : file.text);
      if (dialog.open) status.textContent = success;
    } catch {
      if (dialog.open) status.textContent = failure;
    }
  }
  const copyText = button("Copy contents", { disabled: "" }, () => copy("text", "Contents copied.", "Couldn’t copy the file contents."));
  const copyPath = button("Copy path", { disabled: "" }, () => copy("path", "Path copied.", "Couldn’t copy the file path."));
  const dialog = el("dialog", { class: "remote-file", "aria-labelledby": "remote-file-title", "aria-describedby": "remote-file-location" },
    el("header", { class: "dialog-strip" }, el("h2", { id: "remote-file-title" }, "Remote file"), closeButton),
    el("div", { id: "remote-file-location", class: "remote-file-location" }, el("p", {}, machine), pathLabel, sizeLabel, outside),
    source, el("footer", { class: "remote-file-footer" }, status,
      el("div", { class: "remote-file-actions" }, copyText, copyPath, download), progress, downloadStatus));

  function dispose(restore) {
    if (signal.aborted) return;
    lifetime.abort();
    pageSignal.removeEventListener("abort", retire);
    window.removeEventListener("pagehide", retire);
    dialog.close();
    dialog.remove();
    onClose();
    if (restore) restoreFocus();
  }
  const retire = () => dispose(false);
  dialog.addEventListener("close", () => dispose(true));
  dismissOutside(dialog);
  document.body.append(dialog);
  dialog.showModal();
  pageSignal.addEventListener("abort", retire, { once: true });
  window.addEventListener("pagehide", retire, { once: true });
  if (pageSignal.aborted) queueMicrotask(retire);
  else {
    load();
    inspect();
  }

  async function load() {
    try {
      file = await readRemoteFile(target, run.id, signal);
      if (!dialog.open || signal.aborted) return;
      if (!details) pathLabel.textContent = file.path;
      const text = file.text.replace(/\r\n/g, "\n");
      const count = text.split("\n").length - Number(text.endsWith("\n"));
      const gutter = el("pre", { class: "remote-file-lines", "aria-hidden": "true" },
        Array.from({ length: count }, (_, i) => i + 1).join("\n"));
      const code = el("pre", { class: "remote-file-code" }, sourceCode(file.path, text));
      const line = linkedLine(target, file.path, run.remote.cwd);
      const selected = line && line <= count;
      if (selected) {
        code.dataset.line = line;
        code.style.setProperty("--linked-line", line - 1);
      }
      source.append(gutter, code);
      source.hidden = false;
      copyText.disabled = copyPath.disabled = false;
      status.textContent = selected ? "Line " + line : "";
      if (selected) {
        const lineHeight = parseFloat(getComputedStyle(code).lineHeight);
        source.scrollTop = (line - 1) * lineHeight - source.clientHeight / 2 + lineHeight / 2;
      }
    } catch (error) {
      if (dialog.open && !signal.aborted) {
        previewError = error;
        showPreviewError();
        showInspectError();
      }
    }
  }

  return { get open() { return dialog.open; }, close: retire };
}
