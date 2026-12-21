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

it("uses remote search for providers that support it and preserves selections across searches", async () => {
  const manageQueries: string[] = [];
  let savedPayload: { models: { model: string; display_name?: string }[] } | undefined;
  const fetch = vi.mocked(globalThis.fetch);
  const originalFetch = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/providers") {
      return Response.json({
        providers: [{ id: "or1", name: "OpenRouter", base_url: "https://openrouter.ai/api/v1", provider: "openrouter", enabled: true }],
      });
    }
    if (url.pathname === "/api/tags/manage" && (!init?.method || init.method === "GET")) {
      const q = url.searchParams.get("q") || "";
      manageQueries.push(q);
      if (q === "jev") {
        return Response.json({
          remote_search: true,
          models: [{ model: "typesafe/jev-1.16", display_name: "typesafe/jev-1.16 [OpenRouter]", pipeline_tag: "text-generation" }],
        });
      }
      return Response.json({
        remote_search: true,
        models: [{ model: "openai/gpt-4o", display_name: "openai/gpt-4o [OpenRouter]", pipeline_tag: "text-generation" }],
      });
    }
    if (url.pathname === "/api/tags/manage" && init?.method === "PUT") {
      savedPayload = JSON.parse(String(init.body));
      return Response.json({ models: [] });
    }
    return originalFetch(input, init);
  });

  await mountGateway();
  await clickButton("Providers");
  await vi.waitFor(() => {
    const manageButtons = Array.from(container.querySelectorAll("button")).filter(button => button.textContent === "Manage direct models");
    expect(manageButtons.length).toBe(2);
  });
  const manageButtons = Array.from(container.querySelectorAll("button")).filter(button => button.textContent === "Manage direct models");
  await act(() => { manageButtons[1].click(); });

  const searchInput = await vi.waitFor(() => {
    const input = container.querySelector<HTMLInputElement>('input[aria-label="Search models by ID or name..."]');
    expect(input).not.toBeNull();
    return input!;
  });
  expect(container.textContent).toContain("Provider search");

  // Select initial model before searching.
  const firstCheckbox = await vi.waitFor(() => {
    const checkbox = container.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]');
    expect(checkbox).not.toBeNull();
    return checkbox!;
  });
  await act(() => { firstCheckbox.click(); });

  // Search remotely for "jev".
  await act(() => {
    searchInput.value = "jev";
    searchInput.dispatchEvent(new Event("input"));
  });
  await vi.waitFor(() => {
    expect(container.textContent).toContain("typesafe/jev-1.16");
  });
  expect(manageQueries).toEqual(["", "jev"]);

  const jevCheckbox = container.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]')!;
  await act(() => { jevCheckbox.click(); });
  await clickButton("Save Models");

  await vi.waitFor(() => expect(savedPayload).toBeDefined());
  expect(savedPayload?.models.map(item => item.model)).toEqual(["openai/gpt-4o", "typesafe/jev-1.16"]);
});

it("filters locally without extra requests when provider does not support remote search", async () => {
  const manageCalls: string[] = [];
  let savedPayload: { models: { model: string; display_name?: string }[] } | undefined;
  const fetch = vi.mocked(globalThis.fetch);
  const originalFetch = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/providers") {
      return Response.json({
        providers: [{ id: "oa1", name: "OpenAI", base_url: "https://api.openai.com/v1", provider: "openai", enabled: true }],
      });
    }
    if (url.pathname === "/api/tags/manage" && (!init?.method || init.method === "GET")) {
      manageCalls.push(url.search);
      return Response.json({
        models: [
          { model: "alpha-chat", display_name: "Alpha Chat [OpenAI]", pipeline_tag: "text-generation" },
          { model: "beta-chat", display_name: "Beta Chat [OpenAI]", pipeline_tag: "text-generation" },
        ],
      });
    }
    if (url.pathname === "/api/tags/manage" && init?.method === "PUT") {
      savedPayload = JSON.parse(String(init.body));
      return Response.json({ models: [] });
    }
    return originalFetch(input, init);
  });

  await mountGateway();
  await clickButton("Providers");
  await vi.waitFor(() => {
    const manageButtons = Array.from(container.querySelectorAll("button")).filter(button => button.textContent === "Manage direct models");
    expect(manageButtons.length).toBe(2);
  });
  const manageButtons = Array.from(container.querySelectorAll("button")).filter(button => button.textContent === "Manage direct models");
  await act(() => { manageButtons[1].click(); });

  const searchInput = await vi.waitFor(() => {
    const input = container.querySelector<HTMLInputElement>('input[aria-label="Search models by ID or name..."]');
    expect(input).not.toBeNull();
    return input!;
  });
  expect(container.textContent).toContain("Local filter");

  // Select alpha-chat before filtering to beta.
  const alphaCheckbox = container.querySelector<HTMLInputElement>('[role="dialog"] input[type="checkbox"]')!;
  await act(() => { alphaCheckbox.click(); });

  await act(() => {
    searchInput.value = "beta";
    searchInput.dispatchEvent(new Event("input"));
  });
  await vi.waitFor(() => {
    expect(container.textContent).toContain("beta-chat");
    expect(container.textContent).not.toContain("alpha-chat");
  });
  expect(manageCalls).toEqual(["?provider=oa1"]);

  // "Select all" only checks matching visible models and keeps hidden alpha-chat selected.
  await clickButton("Select all");
  await clickButton("Save Models");
  await vi.waitFor(() => expect(savedPayload).toBeDefined());
  expect(savedPayload?.models.map(item => item.model)).toEqual(["alpha-chat", "beta-chat"]);
});

it("lets ModelServices search OpenRouter and add typesafe/jev-1.16 as a typed-decision service", async () => {
  const manageQueries: string[] = [];
  let saved: { category?: string; members: { source: string; model: string; category?: string }[] } | undefined;
  const fetch = vi.mocked(globalThis.fetch);
  const originalFetch = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/tags/manage") {
      const q = url.searchParams.get("q") || "";
      manageQueries.push(q);
      if (q === "jev") {
        return Response.json({
          remote_search: true,
          models: [
            {
              model: "typesafe/jev-1.16",
              display_name: "typesafe/jev-1.16 [OpenRouter]",
              category: "decision",
              pipeline_tag: "typed-decisions",
              input_modalities: ["text", "image"],
              output_modalities: ["decisions"],
              typed_decisions: true,
              decision_only: true,
            },
          ],
        });
      }
      return Response.json({
        remote_search: true,
        models: [
          { model: "openai/gpt-4o", display_name: "openai/gpt-4o [OpenRouter]", pipeline_tag: "text-generation" },
        ],
      });
    }
    if (url.pathname === "/api/provider-pools" && init?.method === "POST") {
      saved = JSON.parse(String(init.body));
      return Response.json({});
    }
    return originalFetch(input, init);
  });

  await act(() => render(<ModelServices
    providers={[{ id: "or1", name: "OpenRouter", enabled: true, provider: "openrouter", base_url: "https://openrouter.ai/api/v1" }]}
    catalogRequest={{ source: "provider:or1", serial: 1 }}
    onCatalogOpened={() => {}}
    onChanged={async () => {}}
  />, container));

  const searchInput = await vi.waitFor(() => {
    const input = container.querySelector<HTMLInputElement>('input[aria-label="Search candidate models"]');
    expect(input).not.toBeNull();
    return input!;
  });
  await vi.waitFor(() => expect(container.textContent).toContain("openai/gpt-4o"));

  await act(() => {
    searchInput.value = "jev";
    searchInput.dispatchEvent(new Event("input"));
  });
  await vi.waitFor(() => expect(container.textContent).toContain("typesafe/jev-1.16"));
  expect(manageQueries).toEqual(["", "jev"]);

  const capability = container.querySelector<HTMLSelectElement>('select[aria-label="Source capability for typesafe/jev-1.16 [OpenRouter]"]')!;
  expect(capability.selectedOptions[0].textContent).toBe("Auto-detect (Typed decisions)");
  expect(Array.from(capability.options).map(option => option.value)).toContain("decision");

  await clickButton("Add source");
  await clickButton("Save service");
  await vi.waitFor(() => expect(saved).toBeDefined());
  expect(saved?.category).toBe("decision");
  expect(saved?.members[0]).toMatchObject({ source: "provider:or1", model: "typesafe/jev-1.16" });
});

it("defaults ModelServices to showing all services including disabled ones", async () => {
  const fetch = vi.mocked(globalThis.fetch);
  const originalFetch = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname === "/api/provider-pools") {
      return Response.json({
        pools: [
          {
            id: "p-enabled",
            name: "Enabled Service",
            model: "enabled-model",
            enabled: true,
            policy: "weighted",
            members: [{ id: "m1", source: "local", model: "enabled-model" }],
            source_states: { m1: "configured" },
          },
          {
            id: "p-disabled",
            name: "Disabled Service",
            model: "disabled-model",
            enabled: false,
            policy: "weighted",
            members: [{ id: "m2", source: "local", model: "disabled-model" }],
            source_states: { m2: "configured" },
          },
        ],
      });
    }
    return originalFetch(input, init);
  });

  await act(() => render(<ModelServices
    providers={[]}
    catalogRequest={{ source: "local", serial: 0 }}
    onCatalogOpened={() => {}}
    onChanged={async () => {}}
  />, container));

  const visibility = await vi.waitFor(() => {
    const select = container.querySelector<HTMLSelectElement>('select[aria-label="Service visibility"]');
    expect(select).not.toBeNull();
    return select!;
  });
  expect(visibility.value).toBe("all");
  await vi.waitFor(() => {
    expect(container.textContent).toContain("enabled-model");
    expect(container.textContent).toContain("disabled-model");
  });

  await act(() => {
    visibility.value = "available";
    visibility.dispatchEvent(new Event("change"));
  });
  expect(container.textContent).toContain("enabled-model");
  expect(container.textContent).not.toContain("disabled-model");
});
