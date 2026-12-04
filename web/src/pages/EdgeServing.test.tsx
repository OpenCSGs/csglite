// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost/edge?tab=models"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { expect, it, vi } from "vitest";
import { setLocale } from "../i18n";
import { EdgeServing } from "./EdgeServing";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => null, setItem: () => undefined },
  });
});

it.each([
  { name: "chat", protocols: undefined, tokenPrice: 100, mediaPrice: undefined, priceInputs: 2 },
  { name: "image editing", protocols: ["images/edits"], tokenPrice: 0, mediaPrice: 100, priceInputs: 1 },
])("lists models and submits the selected $name service with matching pricing", async ({ protocols, tokenPrice, mediaPrice, priceInputs }) => {
  setLocale("en");
  const serviceID = protocols ? "edge:gateway:image-service" : "edge:gateway:chat-service";
  const unavailableID = "acme/offline";
  const fetcher = vi.fn(async (url: string, options?: RequestInit) => {
    if (url === "/api/edge") {
      return Response.json({
        enabled: true, state: "connected", signed_in: true, model_limit: 1,
        reconnects: 0, applications_changed: 0,
        models: [
          { id: "acme/chat", name: "chat", ready: true },
          { id: serviceID, name: "chat", source: "gateway", ready: true, inference_protocols: protocols },
          { id: unavailableID, name: "offline", ready: false },
        ],
      });
    }
    return Response.json({ data: options?.method === "POST" ? { id: 1 } : [] });
  });
  vi.stubGlobal("fetch", fetcher);
  const container = document.createElement("div");
  document.body.append(container);
  try {
    await act(() => render(<EdgeServing />, container));
    const apply = await vi.waitFor(() => {
      const button = [...container.querySelectorAll("button")].find((item) => item.textContent?.trim() === "Apply for a model");
      expect(button).toBeDefined();
      return button!;
    });
    await act(() => apply.click());
    const dialog = container.querySelector<HTMLElement>('[role="dialog"]')!;
    const selector = await vi.waitFor(() => {
      const select = dialog.querySelector("select");
      expect([...select?.options ?? []].some((option) => option.value === serviceID)).toBe(true);
      return select!;
    });
    const groups = [...selector.querySelectorAll("optgroup")];
    expect(groups.map((group) => group.label)).toEqual(["Local deployment", "Model service"]);
    expect(groups.map((group) => group.querySelector("option")?.value)).toEqual(["acme/chat", serviceID]);
    expect([...selector.options].find((option) => option.value === unavailableID)?.disabled).toBe(true);
    await act(() => {
      selector.value = serviceID;
      selector.dispatchEvent(new Event("change", { bubbles: true }));
    });
    const prices = dialog.querySelectorAll<HTMLInputElement>('input[inputmode="decimal"]');
    expect(prices).toHaveLength(priceInputs);
    await act(() => {
      for (const price of prices) {
        price.value = "1.00";
        price.dispatchEvent(new Event("input", { bubbles: true }));
      }
    });
    await act(() => dialog.querySelector<HTMLButtonElement>('button[type="submit"]')!.click());
    await vi.waitFor(() => {
      const submission = fetcher.mock.calls.find(([url, options]) => url === "/api/edge/applications" && options?.method === "POST");
      const payload = JSON.parse(String(submission?.[1]?.body));
      expect(payload).toMatchObject({
        model_name: "chat", local_model_id: serviceID, prompt_price: tokenPrice, completion_price: tokenPrice,
      });
      expect(payload.media_price).toBe(mediaPrice);
    });
  } finally {
    await act(() => render(null, container));
    container.remove();
    vi.unstubAllGlobals();
  }
});

it("shows the billing unit for each shared model", async () => {
  setLocale("en");
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    if (url === "/api/edge") {
      return Response.json({ signed_in: true, enabled: true, state: "connected", models: [] });
    }
    if (url.startsWith("/api/edge/applications")) {
      return Response.json({ data: [
        { id: 1, status: "pending", public_model_id: "org/chat", local_model_id: "org/chat", prompt_price: 10, completion_price: 20 },
        { id: 2, status: "pending", public_model_id: "org/image", local_model_id: "org/image", inference_protocols: ["images/generations"], media_price: 30 },
      ] });
    }
    return Response.json({ data: [] });
  }));
  const container = document.createElement("div");
  document.body.append(container);
  try {
    await act(() => render(<EdgeServing />, container));
    await vi.waitFor(() => {
      const headers = [...container.querySelectorAll("thead th")].map((cell) => cell.textContent);
      expect(headers).toContain("Price");
      const [chat, image] = container.querySelectorAll("tbody tr");
      expect(chat?.textContent).toContain("Input ¥0.10 per M tokens");
      expect(chat?.textContent).toContain("Output ¥0.20 per M tokens");
      expect(image?.textContent).toContain("Media ¥0.30 per result");
      expect(image?.textContent).not.toContain("tokens");
    });
  } finally {
    await act(() => render(null, container));
    container.remove();
    vi.unstubAllGlobals();
  }
});
