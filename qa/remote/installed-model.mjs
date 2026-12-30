// Started only inside the qualified Linux journey namespace.
import { mkdirSync, renameSync, writeFileSync } from "node:fs";
import { configureStandIn, startStandIn } from "./runtime-stand-in.mjs";

const standIn = await startStandIn((req, res) => {
  if (req.method === "GET" && req.url === "/qa/state") {
    // Return only the synthetic markers, not provider bodies or tool results.
    const turns = standIn.received.flatMap(({ runtime, text, afterTool, model }) => {
      const marker = text.match(/\bLUNAR-QA-(FIRST|FOLLOW|HOLD|QUEUE)\b/g)?.at(-1);
      return marker && !afterTool ? [{ runtime, marker, model }] : [];
    });
    res.end(JSON.stringify({ held: Boolean(standIn.release), turns }));
  } else if (req.method === "POST" && req.url === "/qa/release" && standIn.release) {
    standIn.release();
    res.end("released");
  } else return false;
  return true;
});

const home = process.env.HOME;
const codexHome = home + "/codex";
const claudeHome = home + "/claude";
for (const directory of [codexHome, claudeHome]) mkdirSync(directory);
const env = configureStandIn(standIn.modelURL, { home, codexHome, claudeHome });
writeFileSync(codexHome + "/auth.json", JSON.stringify({ OPENAI_API_KEY: "sk-lunar-qa-synthetic" }), { mode: 0o600 });
writeFileSync("/tmp/model.tmp", JSON.stringify({ env, url: standIn.modelURL }), { mode: 0o600 });
renameSync("/tmp/model.tmp", "/tmp/model.json");
