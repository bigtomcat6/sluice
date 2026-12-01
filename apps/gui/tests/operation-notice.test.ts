// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { defineComponent, h } from "vue";
import { useOperationNotice } from "../src/composables/useOperationNotice";

const wrappers: ReturnType<typeof mount>[] = [];
function setup() {
  vi.useFakeTimers(); let notice!: ReturnType<typeof useOperationNotice>;
  const wrapper = mount(defineComponent({ setup() { notice = useOperationNotice(); return () => h("div", notice.current.value?.text); } }));
  wrappers.push(wrapper); return { notice, wrapper };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); });

it("clears at exactly 8000ms, replacing identical text starts a fresh lifetime", async () => {
  const { notice } = setup(); notice.begin().success("已保存");
  await vi.advanceTimersByTimeAsync(7999); expect(notice.current.value?.text).toBe("已保存");
  notice.begin().success("已保存"); await vi.advanceTimersByTimeAsync(1); expect(notice.current.value?.text).toBe("已保存");
  await vi.advanceTimersByTimeAsync(7998); expect(notice.current.value?.text).toBe("已保存");
  await vi.advanceTimersByTimeAsync(1); expect(notice.current.value).toBeNull();
});

it("new operation clears immediately; stale tickets and old timers cannot overwrite or clear a new error", async () => {
  const { notice } = setup(), old = notice.begin(); old.success("旧结果");
  await vi.advanceTimersByTimeAsync(7999);
  const next = notice.begin(); expect(notice.current.value).toBeNull(); next.error("失败");
  old.success("过时完成"); old.error("过时失败"); old.update("过时快照");
  await vi.advanceTimersByTimeAsync(8001); expect(notice.current.value).toEqual({ text: "失败", error: true });
  notice.pageChanged(); await vi.advanceTimersByTimeAsync(8000); expect(notice.current.value?.text).toBe("失败");
  notice.dismiss(); expect(notice.current.value).toBeNull(); next.error("关闭后迟到"); expect(notice.current.value).toBeNull();
});

it("page changes clear transient results and invalidate pending callbacks, but keep an existing error until the next operation", () => {
  const { notice } = setup(), first = notice.begin(); first.success("成功"); notice.pageChanged();
  expect(notice.current.value).toBeNull(); first.success("迟到"); expect(notice.current.value).toBeNull();
  const pending = notice.begin(); notice.pageChanged(); pending.error("旧页面迟到错误"); expect(notice.current.value).toBeNull();
  notice.begin().error("错误"); notice.pageChanged(); expect(notice.current.value?.text).toBe("错误");
  notice.begin(); expect(notice.current.value).toBeNull();
});

it("snapshot clarification neither restarts the timer nor resurrects an expired or dismissed result", async () => {
  const { notice } = setup(), result = notice.begin(); result.success("等待快照");
  await vi.advanceTimersByTimeAsync(7999); result.update("已切到 b");
  expect(notice.current.value?.text).toBe("已切到 b"); await vi.advanceTimersByTimeAsync(1); expect(notice.current.value).toBeNull();
  result.update("已切到 c"); expect(notice.current.value).toBeNull();
  const next = notice.begin(); next.success("等待快照"); notice.dismiss(); next.update("已切到 b"); expect(notice.current.value).toBeNull();
});

it("unmount cancels owned timer and invalidates all late result callbacks", async () => {
  const { notice, wrapper } = setup(), result = notice.begin(); result.success("完成");
  expect(vi.getTimerCount()).toBe(1); wrapper.unmount(); expect(vi.getTimerCount()).toBe(0);
  result.success("迟到"); result.error("迟到错误"); result.update("迟到快照"); await vi.advanceTimersByTimeAsync(8000);
  expect(notice.current.value).toBeNull();
});

it("page navigation keeps the current error ticket alive for same-operation clarification, but dismiss still cancels it", () => {
  const { notice } = setup(), result = notice.begin(); result.error("配置冲突"); notice.pageChanged();
  result.error("配置冲突，已重新加载"); expect(notice.current.value?.text).toBe("配置冲突，已重新加载");
  notice.dismiss(); result.error("迟到"); expect(notice.current.value).toBeNull();
});

it.each(["expiry", "navigation"])("an opted-in current operation keeps error eligibility after %s without late success resurrection", async boundary => {
  const { notice } = setup(), result = notice.begin({ retainError: true }); result.success("已保存");
  if (boundary === "expiry") await vi.advanceTimersByTimeAsync(8000); else notice.pageChanged();
  expect(notice.current.value).toBeNull(); result.success("迟到成功"); result.update("迟到快照"); expect(notice.current.value).toBeNull();
  result.error("刷新失败"); expect(notice.current.value).toEqual({ text: "刷新失败", error: true });
  notice.pageChanged(); await vi.advanceTimersByTimeAsync(9000); expect(notice.current.value?.text).toBe("刷新失败");
  notice.dismiss(); result.error("关闭后错误"); expect(notice.current.value).toBeNull();
  const old = notice.begin({ retainError: true }); old.success("旧操作"); notice.begin().success("新操作");
  await vi.advanceTimersByTimeAsync(8000); old.error("过时错误"); expect(notice.current.value).toBeNull();
});

it("a background read captures eligibility without clearing an existing result or overriding a newer user operation", async () => {
  const { notice } = setup(); notice.begin().success("已复制");
  const background = notice.begin({ background: true }); expect(notice.current.value?.text).toBe("已复制");
  await vi.advanceTimersByTimeAsync(7999); expect(notice.current.value?.text).toBe("已复制");
  notice.begin().error("新操作错误"); background.error("旧后台读取失败"); expect(notice.current.value?.text).toBe("新操作错误");
  const next = notice.begin({ background: true }); next.error("当前读取失败"); expect(notice.current.value?.text).toBe("当前读取失败");
});
