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

import { renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

const hoisted = vi.hoisted(() => ({
  remove: vi.fn(),
  addConfirmation: vi.fn(),
  isPending: false,
}));

vi.mock("@agent-management-platform/api-client", () => ({
  useDeleteBudget: () => ({
    mutate: hoisted.remove,
    isPending: hoisted.isPending,
  }),
}));
vi.mock("@agent-management-platform/shared-component", () => ({
  useConfirmationDialog: () => ({ addConfirmation: hoisted.addConfirmation }),
}));

import { useConfirmDeleteBudget } from "./useConfirmDeleteBudget";

beforeEach(() => {
  hoisted.remove.mockReset();
  hoisted.addConfirmation.mockReset();
  hoisted.isPending = false;
});

describe("useConfirmDeleteBudget", () => {
  it("asks first, naming the budget and warning that history goes and it cannot be undone", () => {
    const { result } = renderHook(() => useConfirmDeleteBudget("acme"));
    result.current.confirmDelete("eng-monthly", "Engineering monthly", vi.fn());
    expect(hoisted.addConfirmation).toHaveBeenCalledTimes(1);
    const dialog = hoisted.addConfirmation.mock.calls[0][0];
    expect(dialog.title).toBe("Delete Budget?");
    expect(dialog.description).toContain('"Engineering monthly"');
    expect(dialog.description).toContain("spend history");
    expect(dialog.description).toContain("cannot be undone");
    expect(dialog.confirmButtonText).toBe("Delete");
    expect(dialog.confirmButtonColor).toBe("error");
    expect(dialog.analytics).toEqual({ entity: "budget", action: "delete" });
    // Nothing is deleted until the dialog is confirmed.
    expect(hoisted.remove).not.toHaveBeenCalled();
  });

  it("deletes the budget by its name when confirmed, then reports it", () => {
    const onDeleted = vi.fn();
    const { result } = renderHook(() => useConfirmDeleteBudget("acme"));
    result.current.confirmDelete(
      "eng-monthly",
      "Engineering monthly",
      onDeleted,
    );
    hoisted.addConfirmation.mock.calls[0][0].onConfirm();
    expect(hoisted.remove).toHaveBeenCalledWith(
      { orgName: "acme", budgetName: "eng-monthly" },
      expect.objectContaining({ onSuccess: expect.any(Function) }),
    );
    expect(onDeleted).not.toHaveBeenCalled();
    hoisted.remove.mock.calls[0][1].onSuccess();
    expect(onDeleted).toHaveBeenCalledTimes(1);
  });

  it("does not need a callback", () => {
    const { result } = renderHook(() => useConfirmDeleteBudget("acme"));
    result.current.confirmDelete("eng-monthly", "Engineering monthly");
    hoisted.addConfirmation.mock.calls[0][0].onConfirm();
    expect(() => hoisted.remove.mock.calls[0][1].onSuccess()).not.toThrow();
  });

  it("tells while the delete is running", () => {
    hoisted.isPending = true;
    const { result } = renderHook(() => useConfirmDeleteBudget("acme"));
    expect(result.current.isDeleting).toBe(true);
  });
});
