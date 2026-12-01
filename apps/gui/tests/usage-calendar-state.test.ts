// @vitest-environment jsdom
import {afterEach,it,expect,vi} from "vitest";
import {mount,flushPromises} from "@vue/test-utils";
import {defineComponent,ref} from "vue";
import {useUsageHeatmap} from "../src/composables/useUsageHeatmap";
import {hotSnapshotFixture as snapshotFixture} from "./control/test-fixtures";
import type {FetchLike} from "../src/control/api/client";
import type {UsageQuery} from "../src/control/usage-types";
const query=():UsageQuery=>({time:{kind:"today",timezone:"UTC"},endpoint:{mode:"all"},provider:{mode:"all"},model:{mode:"all"},bucket:"day",sort:"tokens"});
const wrappers:{unmount():void}[]=[];
afterEach(()=>{wrappers.splice(0).forEach(w=>w.unmount());vi.useRealTimers()});
it("calendar reads UTC and legacy separately, ignores time choices, and halts automatic retries on unsupported",async()=>{
 vi.useFakeTimers();let calls=0;const fetch:FetchLike=async()=>{calls++;return new Response("",{status:404})};const filters=ref(query());let flow:ReturnType<typeof useUsageHeatmap>|undefined;
 const w=mount(defineComponent({setup(){flow=useUsageHeatmap(filters,ref(snapshotFixture()),ref(true),fetch);return()=>null}}));wrappers.push(w);await flushPromises();
 // One UTC read and one independent legacy read at mount.
 expect(calls).toBe(2);expect(flow?.unsupported.value).toBe(true);
 filters.value={...filters.value,time:{kind:"7d",timezone:"UTC"}};await flushPromises();await vi.advanceTimersByTimeAsync(300001);expect(calls).toBe(2);
 filters.value={...filters.value,provider:{mode:"key",key:"a"}};await flushPromises();expect(calls).toBe(4);
 // A statistics-timezone change is a new calendar scope, unlike a page range.
 filters.value={...filters.value,time:{kind:"7d",timezone:"Australia/Sydney"}};await flushPromises();expect(calls).toBe(6);
});
