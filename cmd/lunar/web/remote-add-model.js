// Complete only at the end of the text. An exact alias is already a choice.
export function completion(value, choices) {
  return value && !choices.includes(value)
    ? choices.find((name) => name.startsWith(value) && name.length > value.length) ?? ""
    : "";
}

export function directoryCompletion(prefix, names, elapsed) {
  if (!(elapsed < 200)) return "";
  const parent = prefix.slice(0, prefix.lastIndexOf("/") + 1);
  const leaf = prefix.slice(parent.length);
  const name = names.find((name) => name.length > leaf.length && name.startsWith(leaf)
    && !/[\/\p{Cc}\p{Cf}\u2028\u2029\ufffd]/u.test(name));
  return name ? parent + name : "";
}
