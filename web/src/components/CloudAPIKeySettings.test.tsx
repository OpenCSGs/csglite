// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { afterEach, describe, expect, it, vi } from "vitest";
import { startCloudBrowserLogin } from "../api/client";
import { cloudAuth, communitySettings } from "../cloudAccount";
import { setLocale } from "../i18n";
import { CloudAPIKeySettings } from "./CloudAPIKeySettings";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => null, setItem: () => undefined },
  });
});

let container: HTMLDivElement | undefined;

describe("CloudAPIKeySettings OAuth support", () => {
  afterEach(async () => {
    if (container) {
      await act(() => render(null, container!));
      container.remove();
      container = undefined;
    }
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    cloudAuth.value = null;
    communitySettings.value = null;
    setLocale("en");
  });

  it("renders OAuth session status in English and Chinese", async () => {
    cloudAuth.value = {
      auth_mode: "oauth",
      has_token: true,
      authenticated: true,
      login_url: "https://opencsg.com/login",
      access_token_url: "https://opencsg.com/settings/access-token",
      has_api_key: true,
      api_key_source: "oauth",
    };

    container = document.createElement("div");
    document.body.appendChild(container);

    setLocale("en");
    await act(() => render(<CloudAPIKeySettings />, container!));
    expect(container.querySelector('[role="status"]')?.textContent).toContain("OpenCSG OAuth");

    setLocale("zh");
    await act(() => render(<CloudAPIKeySettings />, container!));
    expect(container.querySelector('[role="status"]')?.textContent).toContain("OpenCSG OAuth");
  });

  it("sends callback_mode=loopback when starting loopback browser login", async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      new Response(JSON.stringify({ login_url: "https://opencsg-stg.com/oauth/authorize?flow_token=abc", auth_mode: "oauth" }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    const res = await startCloudBrowserLogin({ callback_mode: "loopback" });
    expect(res.auth_mode).toBe("oauth");
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/cloud/auth/login",
      expect.objectContaining({
        method: "POST",
        body: JSON.stringify({ callback_mode: "loopback" }),
      }),
    );
  });
});
