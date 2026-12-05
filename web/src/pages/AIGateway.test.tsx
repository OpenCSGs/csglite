// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { LocationProvider } from "preact-iso";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { AIGateway } from "./AIGateway";
import { ModelServices } from "../components/ModelServices";
import { setLocale } from "../i18n";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => null, setItem: () => undefined },
  });
});

let container: HTMLDivElement;

beforeEach(() => {
  setLocale("en");
  container = document.createElement("div");
  document.body.append(container);
  Object.defineProperties(HTMLDialogElement.prototype, {
    showModal: { configurable: true, value() { this.open = true; } },
    close: { configurable: true, value() { this.open = false; } },
  });
  vi.stubGlobal("fetch", vi.fn(async (input: string) => {
    const path = new URL(input, "http://localhost").pathname;
    const bodies: Record<string, unknown> = {
      "/api/settings": { cloud_provider_enabled: true, cloud_provider_name: "Test provider" },
      "/api/providers": { providers: [] },
      "/api/provider-pools": { pools: [] },
      "/api/api-keys": { auth_enabled: false, keys: [] },
      "/api/api-usage": { summary: {}, daily: [], keys: [], providers: [], models: [] },
      "/api/cluster": { mode: "lan", members: [] },
      "/api/tags": { models: [] },
      "/api/tags/manage": { models: [] },
    };
    if (!(path in bodies)) throw new Error(`Unexpected request: ${input}`);
    return new Response(JSON.stringify(bodies[path]), { headers: { "Content-Type": "application/json" } });
  }));
});

afterEach(async () => {
  await act(() => { render(null, container); });
  container.remove();
  vi.unstubAllGlobals();
});

async function mountGateway() {
  await act(() => { render(<LocationProvider><AIGateway /></LocationProvider>, container); });
}

async function clickButton(label: string) {
  await vi.waitFor(async () => {
    const button = Array.from(container.querySelectorAll("button")).find(button => button.textContent === label);
    expect(button, `button ${label}: ${container.textContent}`).toBeDefined();
    await act(() => { button!.click(); });
  });
}

it("opens the provider catalog only for a new publish action, not when returning to the gateway", async () => {
  await mountGateway();
  expect(container.querySelector("dialog[open]")).toBeNull();

  for (let visit = 0; visit < 2; visit++) {
    await clickButton("Providers");
    await clickButton("Publish models");
    expect(container.querySelector("dialog[open]")).not.toBeNull();
    expect(container.querySelector<HTMLSelectElement>('select[aria-label="Source"]')?.value).toBe("cloud");
    await clickButton("Close");
    expect(container.querySelector("dialog[open]")).toBeNull();

    // The router unmounts the page when another navigation item is selected.
    await act(() => { render(null, container); });
    await mountGateway();
    expect(container.querySelector("dialog[open]")).toBeNull();
  }

  await clickButton("Add model");
  const defaultPolicy = container.querySelector<HTMLOptionElement>('dialog[open] option[value="weighted"]');
  expect(defaultPolicy?.selected).toBe(true);
  expect(defaultPolicy?.textContent).toBe("Weighted Routing");
});

it("lets a user correct a vLLM capability and add sources without randomUUID", async () => {
  vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) });
  let saved: { policy: string; members: { source: string; model: string; category?: string }[] } | undefined;
  const fetch = vi.mocked(globalThis.fetch);
  const originalFetch = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const path = new URL(String(input), "http://localhost").pathname;
    if (path === "/api/tags" || path === "/api/tags/manage") {
      const models = path === "/api/tags"
        ? [{ model: "local-embed", pipeline_tag: "feature-extraction" }]
        : [{ model: "product-search", pipeline_tag: "text-generation" }];
      return Response.json({ models });
    }
    if (path === "/api/provider-pools" && init?.method === "POST") {
      saved = JSON.parse(String(init.body));
      return Response.json({});
    }
    return originalFetch(input, init);
  });

  await act(() => render(<ModelServices
    providers={[{ id: "vllm", name: "Mock vLLM", enabled: true, base_url: "http://mock/v1" }]}
    catalogRequest={{ source: "local", serial: 1 }}
    onCatalogOpened={() => {}}
    onChanged={async () => {}}
  />, container));
  await clickButton("Add source");
  const source = container.querySelector<HTMLSelectElement>('select[aria-label="Source"]')!;
  await act(() => {
    source.value = "provider:vllm";
    source.dispatchEvent(new Event("change"));
  });
  const capability = await vi.waitFor(() => {
    const select = container.querySelector<HTMLSelectElement>('select[aria-label="Source capability for product-search"]');
    expect(select).not.toBeNull();
    return select!;
  });
  const incompatible = Array.from(container.querySelectorAll("button")).find(button => button.textContent === "Different capability");
  expect(incompatible?.disabled).toBe(true);
  expect(capability.selectedOptions[0].textContent).toBe("Auto-detect (Chat)");
  await act(() => {
    capability.value = "embedding";
    capability.dispatchEvent(new Event("change"));
  });
  await clickButton("Add source");
  const confirmation = Array.from(container.querySelectorAll("label")).find(label => label.textContent?.includes("I have checked that these sources"));
  await act(() => confirmation!.querySelector("input")!.click());
  await clickButton("Save service");
  await vi.waitFor(() => expect(saved?.policy).toBe("weighted"));
  expect(saved?.members[1]).toMatchObject({
    id: expect.stringMatching(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/),
    source: "provider:vllm",
    model: "product-search",
    category: "embedding",
  });
});
