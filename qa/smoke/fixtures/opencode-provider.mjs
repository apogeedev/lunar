import { readFileSync } from "node:fs";

const baseURL = readFileSync(new URL("./model-url", import.meta.url), "utf8");
const providerID = "example-provider";

export default {
  id: "lunar-example-provider",
  async setup(ctx) {
    // The catalog is initially readable while this local plugin is loading.
    await new Promise((resolve) => setTimeout(resolve, 900));
    await ctx.integration.transform((editor) => {
      editor.update(providerID, (entry) => { entry.name = "Example Provider"; });
      editor.method.update({ integrationID: providerID, method: { type: "key", label: "Fixture key" } });
    });
    const connection = await ctx.integration.connection.active(providerID);
    if (!connection) return;
    const credential = await ctx.integration.connection.resolve(connection);
    if (credential?.type !== "key") return;
    await ctx.provider.transform((editor) => editor.add({
      info: {
        id: providerID, name: "Example Provider", integrationID: providerID, activation: "enabled",
        package: "@opencode/ai/providers/openai-compatible",
        settings: { baseURL, apiKey: credential.key },
      },
      models: [{
        id: "example-model", modelID: "example-model", name: "Example Model", providerID,
        capabilities: { tools: true, input: ["text"], output: ["text"] },
        cost: [], time: { released: 0 }, status: "active", enabled: true,
        limit: { context: 32000, output: 2048 }, variants: [],
      }],
    }));
  },
};
