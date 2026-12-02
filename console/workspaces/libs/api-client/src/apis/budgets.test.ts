/**
 * Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
 *
 * Choreo Labs licenses this file to you under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing,
 * software distributed under the License is distributed on an
 * "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
 * KIND, either express or implied.  See the License for the
 * specific language governing permissions and limitations
 * under the License.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { httpDELETE, httpGET, httpPOST, httpPUT } from "../utils";
import {
  budgetListSearchParams,
  createBudget,
  deleteBudget,
  getBudget,
  getBudgetUsage,
  importBudgets,
  listAllBudgets,
  listBudgets,
  updateBudget,
} from "./budgets";
import { getCosts } from "./costs";
import { getPricing } from "./pricing";

const auth = vi.hoisted(() => ({ backendFetch: vi.fn() }));
vi.mock("@agent-management-platform/auth", async (importOriginal) => ({
  ...(await importOriginal<object>()),
  backendFetch: auth.backendFetch,
}));
vi.mock("@agent-management-platform/types", async (importOriginal) => ({
  ...(await importOriginal<object>()),
  globalConfig: { apiBaseUrl: "/api-base" },
}));
vi.mock("../utils", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../utils")>()),
  httpGET: vi.fn(),
  httpPOST: vi.fn(),
  httpPUT: vi.fn(),
  httpDELETE: vi.fn(),
}));

const ORG = "/api/v1/orgs/acme%20corp";
const org = { orgName: "acme corp" };
const budget = { orgName: "acme corp", budgetName: "org-daily" };
const kind = {
  apiVersion: "gateway.api-platform.choreolabs.com/v1",
  kind: "Budget",
  metadata: { name: "org-daily" },
} as never;
const getToken = async () => "jwt";
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

beforeEach(() => {
  vi.mocked(httpGET).mockReset().mockImplementation(async () => json({}));
  vi.mocked(httpPOST).mockReset().mockImplementation(async () => json({}, 201));
  vi.mocked(httpPUT).mockReset().mockImplementation(async () => json({}));
  vi.mocked(httpDELETE)
    .mockReset()
    .mockImplementation(async () => new Response(null, { status: 204 }));
});

describe("budgets API", () => {
  it("lists with every filter, repeating filter for AND", async () => {
    await listBudgets(
      org,
      {
        filter: ["llmProvider:mock-openai", "project:shop"],
        search: "daily",
        status: "active",
        limit: 10,
        offset: 20,
      },
      getToken,
    );
    expect(httpGET).toHaveBeenCalledWith(`${ORG}/budgets`, {
      searchParams: [
        ["filter", "llmProvider:mock-openai"],
        ["filter", "project:shop"],
        ["search", "daily"],
        ["status", "active"],
        ["limit", "10"],
        ["offset", "20"],
      ],
      token: "jwt",
    });
  });

  it("sends no search params without a query", () => {
    expect(budgetListSearchParams()).toEqual([]);
    expect(budgetListSearchParams({ offset: 0 })).toEqual([["offset", "0"]]);
  });

  it("reads, creates, updates and deletes one budget", async () => {
    await getBudget(budget, getToken);
    expect(httpGET).toHaveBeenCalledWith(`${ORG}/budgets/org-daily`, { token: "jwt" });
    await createBudget(org, kind, getToken);
    expect(httpPOST).toHaveBeenCalledWith(`${ORG}/budgets`, kind, { token: "jwt" });
    await updateBudget(budget, kind, getToken);
    expect(httpPUT).toHaveBeenCalledWith(`${ORG}/budgets/org-daily`, kind, { token: "jwt" });
    await expect(deleteBudget(budget, getToken)).resolves.toBeUndefined();
    expect(httpDELETE).toHaveBeenCalledWith(`${ORG}/budgets/org-daily`, { token: "jwt" });
  });

  it("pages a budget's usage", async () => {
    await getBudgetUsage(budget, { limit: 5, offset: 0 }, getToken);
    expect(httpGET).toHaveBeenCalledWith(`${ORG}/budgets/org-daily/usage`, {
      searchParams: { limit: "5", offset: "0" },
      token: "jwt",
    });
  });

  it("refuses a missing organization or budget name", async () => {
    await expect(listBudgets({ orgName: undefined })).rejects.toThrow("orgName");
    await expect(getBudget({ orgName: "acme", budgetName: undefined })).rejects.toThrow("budgetName");
  });
});

describe("listAllBudgets", () => {
  it("reads pages of 100 with the filter and returns every budget", async () => {
    vi.mocked(httpGET).mockImplementation(async (_url, opts) => {
      const pairs = Object.fromEntries((opts as { searchParams: string[][] }).searchParams);
      const n = Math.max(0, Math.min(Number(pairs.limit), 230 - Number(pairs.offset)));
      const budgets = Array.from({ length: n }, (_, i) => ({ metadata: { name: `b${i}` } }));
      return json({ budgets, total: 230 });
    });
    const all = await listAllBudgets(org, { filter: ["project:shop"] }, getToken);
    expect(all.budgets).toHaveLength(230);
    expect(all).toMatchObject({ total: 230, limit: 230, offset: 0 });
    const offsets = vi.mocked(httpGET).mock.calls.map(([, o]) =>
      (o as { searchParams: string[][] }).searchParams.find(([k]) => k === "offset")?.[1],
    );
    expect(offsets).toEqual(["0", "100", "200"]);
    const firstCall = vi.mocked(httpGET).mock.calls[0][1] as { searchParams: string[][] };
    const first = firstCall.searchParams;
    expect(first).toContainEqual(["filter", "project:shop"]);
  });
});

describe("costs and pricing API", () => {
  it("repeats filter for AND and sends groupBy", async () => {
    const filter = ["project:shop", "llmProvider:mock-openai"];
    await getCosts(org, { groupBy: "agent", filter }, getToken);
    expect(httpGET).toHaveBeenCalledWith(`${ORG}/costs`, {
      searchParams: [
        ["groupBy", "agent"],
        ["filter", "project:shop"],
        ["filter", "llmProvider:mock-openai"],
      ],
      token: "jwt",
    });
  });

  it("sends only the pricing query that is set", async () => {
    await getPricing(org, { search: "gpt", sort: "provider", limit: 25, offset: 0 }, getToken);
    expect(httpGET).toHaveBeenCalledWith(`${ORG}/pricing`, {
      searchParams: { search: "gpt", sort: "provider", limit: "25", offset: "0" },
      token: "jwt",
    });
  });
});

describe("importBudgets", () => {
  afterEach(() => auth.backendFetch.mockReset());
  const csv = "name,amount\norg-daily,15.00\n";
  const result = { dryRun: true, applied: false, summary: { valid: 1, error: 0 }, results: [] };

  it("posts the file as text/csv with the token and options", async () => {
    auth.backendFetch.mockResolvedValue(json(result));
    const query = { dryRun: true, onExisting: "update" } as const;
    await expect(importBudgets(org, csv, query, getToken)).resolves.toEqual(result);
    const [url, init] = auth.backendFetch.mock.calls[0];
    expect(url).toBe(`/api-base${ORG}/budgets/import?dryRun=true&onExisting=update`);
    expect(init).toEqual({
      method: "POST",
      headers: { "Content-Type": "text/csv", Authorization: "Bearer jwt" },
      body: csv,
    });
  });

  it("returns a file with row errors like a success", async () => {
    const summary = { valid: 0, error: 1 };
    const withErrors = { ...result, summary, results: [{ row: 2, errors: [] }] };
    auth.backendFetch.mockResolvedValue(json(withErrors, 400));
    await expect(importBudgets(org, csv)).resolves.toEqual(withErrors);
  });

  it("throws any other error with the server's message and status", async () => {
    auth.backendFetch.mockResolvedValue(json({ code: "INVALID_CSV", message: "bad header" }, 400));
    await expect(importBudgets(org, csv)).rejects.toMatchObject({
      message: "bad header",
      status: 400,
      body: { code: "INVALID_CSV" },
    });
  });

  it("throws the status when the body is not JSON", async () => {
    auth.backendFetch.mockResolvedValue(new Response("bad gateway", { status: 502 }));
    await expect(importBudgets(org, csv)).rejects.toMatchObject({ status: 502 });
  });
});
