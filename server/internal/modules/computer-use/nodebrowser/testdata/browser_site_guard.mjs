import { readFileSync } from "node:fs";
import { createContext, runInContext } from "node:vm";

Error.stackTraceLimit = 1; // the node keeps an error's last lines, what went wrong among them
const source = readFileSync(process.argv[2], "utf8");
const asked = process.env.PERSONA_BROWSER_SITE_SCENARIO || "allow";
const atOnce = asked.startsWith("sync-"); // an ego whose page.url() is no promise and whose task.page is a page too
const scenario = atOnce ? asked.slice(5) : asked;
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
const nativeJSONParse = JSON.parse;
const nativeJSONStringify = JSON.stringify;
const nativeString = String;
const openedSpaces = [];

// Persona's web app in the persona scenarios: the page goes there by itself a moment after it opens.
const personaApp = "https://persona.example/home";
const later = { "persona-jump": personaApp, "persona-worker": personaApp, "persona-frame": "http://192.0.2.5:18660/" };

function event(url, resourceType, requestId, frameId = "main") {
  return {
    method: "Fetch.requestPaused",
    params: {
      requestId,
      resourceType,
      frameId,
      request: { url },
    },
  };
}

class FakeLocator {
  constructor(page, target) {
    this.page = page;
    this.target = target;
  }

  first() {
    return new FakeLocator(this.page, this.target + " first");
  }

  filter({ has }) {
    if (!(has instanceof FakeLocator)) throw new Error("has must be a locator");
    return new FakeLocator(this.page, this.target + " with " + has.target);
  }

  async innerText() {
    return " " + this.target + " ";
  }

  async click() {
    return this.page.click(this.target);
  }
}

class FakePage {
  constructor(name = "p1") {
    this.name = name;
    this.current = "about:blank";
    this.queued = [];
    this.calls = [];
    this.gotoCalls = [];
    this.fetch = false;
    this.pageOn = false;
    this.scripts = new Map();
    this.empty = false;
    this.arriving = null;
  }

  // go is the page navigating by itself. Fetch sees the request when it is on and no service worker answers; what the
  // new document then runs first are the scripts added for it, with Page on, and after them once, as in Chromium: each
  // at the top level of the page, where the page's own script reads what they declare.
  go(url, frameId, once) {
    if (this.fetch && scenario !== "persona-worker") {
      this.queued[this.queued.length] = event(url, "Document", "go-" + frameId, frameId);
      return;
    }
    let empty = false;
    const page = { URL, console };
    Object.defineProperty(page, "document", { value: { open() { empty = true; }, close() {} } });
    Object.defineProperty(page, "location", { value: { href: url, origin: new URL(url).origin } });
    createContext(page);
    for (const source of [...(this.pageOn ? this.scripts.values() : []), once || ""]) {
      try { runInContext(source, page); } catch (_) {}
    }
    console.error((empty ? "emptied " : "loaded ") + url + " in " + frameId);
    runInContext("if (typeof siteTheme !== 'undefined') console.error('the page reads ' + siteTheme)", page);
    if (frameId !== "main") return;
    this.current = url;
    this.empty = empty;
  }

  url() {
    return atOnce ? this.current : (async () => this.current)();
  }

  locator(target) {
    return new FakeLocator(this, target);
  }

  viewportSize() {
    return { width: 800, height: 600 };
  }

  async title() {
    return "Fake page";
  }

  // on hands the listener a window already on Persona's web app.
  on(name, listener) {
    const popup = new FakePage("popup");
    popup.current = personaApp;
    listener(popup);
    return this;
  }

  async goto(url, options = {}) {
    this.gotoCalls[this.gotoCalls.length] = url;
    if (url.startsWith("javascript:")) { // it runs in the page, which stays where it is
      console.error("clicked by " + url + " on " + this.current);
      throw new Error("net::ERR_ABORTED");
    }
    this.current = new URL(url).href;
    this.empty = false;
    if (scenario === "redirect" && url.startsWith("https://allowed.example/")) {
      setTimeout(() => { this.queued[this.queued.length] = event("https://evil.example/redirected", "Document", "redirect-1"); }, 10);
    }
    if (later[scenario] && url.startsWith("https://site.example/")) {
      this.arriving = new Promise((resolve) => setTimeout(() => {
        this.go(later[scenario], scenario === "persona-frame" ? "child" : "main");
        resolve();
      }, 10));
    }
    if (scenario === "subresource") {
      setTimeout(() => { this.queued[this.queued.length] = event("https://images.example/pixel.png", "Image", "image-1"); }, 10);
    }
    return { url: this.current, options };
  }

  async reload() {
    return { url: this.current };
  }

  async cdp(method, params = {}) {
    this.calls[this.calls.length] = { method, params };
    if (method === "Page.enable") this.pageOn = true;
    if (method === "Fetch.enable" && scenario === "guard-fails") throw new Error("Fetch.enable is not there");
    if (method === "Fetch.enable") this.fetch = true;
    if (method === "Page.addScriptToEvaluateOnNewDocument") {
      if (scenario === "script-fails") throw new Error("no script can be added");
      this.scripts.set(nativeString(this.scripts.size + 1), params.source);
      console.error("script added");
      return { identifier: nativeString(this.scripts.size) };
    }
    if (method === "Page.removeScriptToEvaluateOnNewDocument") {
      if (scenario === "persona-stuck") throw new Error("the script stays");
      this.scripts.delete(params.identifier);
      console.error("script removed, left " + this.scripts.size);
    }
    if (/^(Network|Page.reset|ServiceWorker)/.test(method)) console.error("sent " + method);
    if (method === "Page.getNavigationHistory") {
      return { entries: [{ id: 1, url: personaApp }, { id: 2, url: "https://site.example/" }] };
    }
    if (method === "Page.reload") this.go(this.current, "main", params.scriptToEvaluateOnLoad);
    if (method === "Fetch.failRequest") console.error("failed " + params.requestId);
    if (method === "Page.getFrameTree") {
      return { frameTree: { frame: { id: "main" } } };
    }
    if (method === "Page.navigate" && params.url.startsWith("javascript:")) console.error("clicked by " + params.url + " on " + this.current);
    if (method === "Page.navigate") {
      const wire = nativeJSONStringify(params);
      this.current = nativeJSONParse(wire).url;
      return { wire };
    }
    if (method === "Fetch.continueRequest" && params.requestId === "image-1") {
      console.error("subresource-continued");
    }
    return {};
  }

  async events() {
    const out = this.queued;
    this.queued = [];
    return out;
  }

  async snapshot() {
    return "snapshot";
  }

  async screenshot() {
    return "/tmp/fake.png";
  }

  async waitForTimeout(ms) {
    await new Promise((resolve) => setTimeout(resolve, ms));
  }

  async waitForEvent(event) {
    if (event === "download") {
      return {
        suggestedFilename: "fixture.txt",
        page: () => new FakePage("download"),
      };
    }
    return null;
  }

  async evaluate() {
    return null;
  }

  // click waits for its target, as ego's does: a page on its way arrives meanwhile.
  async click(target) {
    await this.arriving;
    if (this.empty) throw new Error("no element matches " + target);
    console.error("clicked " + target + " on " + this.current);
    return undefined;
  }

  async fail() {
    throw new Error("it failed");
  }

  async close() {
    console.error("closed " + this.current);
  }

  get mouse() {
    return { click: async (x, y) => { console.error("clicked " + x + "," + y + " on " + this.current); } };
  }

  async waitForLoadState() {
    return undefined;
  }
}

const first = new FakePage();
const task = {
  page: () => first,
  getPage: async () => first,
  pages: async () => [first],
  tabs: async () => [{ targetId: "one", url: first.current, label: "Main", active: true, openedBy: "persona", page: first }],
  newPage: async (...args) => {
    if (args.length) console.error("new page " + nativeJSONStringify(args));
    return new FakePage("p2");
  },
  release: async (page) => page instanceof FakePage,
  adopt: async (page) => {
    if (!(page instanceof FakePage)) throw new Error("adopt needs an UnmanagedPage");
    return page;
  },
  userPage: () => null,
  cdp: async (method, params = {}) => ({
    method: nativeString(method),
    wireMethod: nativeJSONParse(nativeJSONStringify(method)),
    wire: nativeJSONStringify(params),
  }),
  finish: async () => ({ spaces: openedSpaces }),
};

if (atOnce) {
  task.page = new Proxy(() => first, {
    get(_target, key) {
      const value = first[key];
      return typeof value === "function" ? value.bind(first) : value;
    },
  });
}

globalThis.taskSpace = async (name) => {
  openedSpaces[openedSpaces.length] = nativeString(name ?? "");
  if (scenario === "current-disallowed") first.current = "https://evil.example/";
  if (scenario === "persona-parked") first.current = personaApp;
  return task;
};
globalThis.claimTaskSpace = globalThis.taskSpace;
globalThis.takeOverTaskSpace = globalThis.taskSpace;

try {
  await new AsyncFunction(source)();
} catch (error) {
  console.error(error && error.stack || String(error));
  process.exitCode = 1;
}
if (scenario === "persona-stuck") first.go(personaApp, "main"); // the user opens it in the same tab afterwards

setTimeout(() => process.exit(process.exitCode || 0), 20).unref();
