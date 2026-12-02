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

import { describe, expect, it, vi } from "vitest";
import { readAllPages } from "./pagination";

describe("readAllPages", () => {
  it("reads until the total is reached", async () => {
    const page = vi.fn(async (limit: number, offset: number) => ({
      items: Array.from({ length: Math.min(limit, 5 - offset) }, (_, i) => offset + i),
      total: 5,
    }));
    expect(await readAllPages(page, 2)).toEqual([0, 1, 2, 3, 4]);
    expect(page.mock.calls).toEqual([[2, 0], [2, 2], [2, 4]]);
  });

  it("stops on a short page when the API sends no total", async () => {
    const page = vi.fn(async (_limit: number, offset: number) => ({
      items: offset === 0 ? [1, 2] : [3],
      total: undefined,
    }));
    expect(await readAllPages(page, 2)).toEqual([1, 2, 3]);
  });

  it("stops on an empty page even when the total says more", async () => {
    const page = vi.fn(async (_limit: number, offset: number) => ({
      items: offset === 0 ? [1] : [],
      total: 9,
    }));
    expect(await readAllPages(page, 1)).toEqual([1]);
    expect(page).toHaveBeenCalledTimes(2);
  });
});
