import { describe,it,expect } from "vitest";
import { decodeUsageCalendarQuery,decodeUsageCalendar } from "../src/control/usage-calendar";
describe("calendar contract",()=>{
 const q={timezone:"UTC",endpoint:{mode:"all"},provider:{mode:"all"},model:{mode:"all"}};
 it("requires a statistics timezone and keeps the source separate",()=>{
  expect(decodeUsageCalendarQuery(q)).toEqual(q);
  expect(decodeUsageCalendarQuery({...q,source:"legacy"})).toEqual({...q,source:"legacy"});
  expect(()=>decodeUsageCalendarQuery({endpoint:{mode:"all"},provider:{mode:"all"},model:{mode:"all"}})).toThrow();
  expect(()=>decodeUsageCalendarQuery({...q,time:{kind:"today"}})).toThrow();
  expect(()=>decodeUsageCalendarQuery({...q,timezone:"Local"})).toThrow();
  expect(()=>decodeUsageCalendarQuery({...q,source:"other"})).toThrow();
  expect(()=>decodeUsageCalendarQuery({...q,status:null})).toThrow();
 });
 it("rejects missing or unbounded calendar payloads",()=>{expect(()=>decodeUsageCalendar({})).toThrow();expect(()=>decodeUsageCalendar({days:Array(372).fill({})})).toThrow()});
 it("accepts both retention metadata values and preserves them",()=>{
  const known_tokens={value:1,known_samples:1,candidate_samples:1,unknown_samples:0,availability:"available"};
  const calendar=(retention_days:number)=>({
   server_epoch:"epoch-1",
   query_identity:"a".repeat(64),
   read_started:"2026-11-02T00:00:00Z",
   read_finished:"2026-11-02T00:00:01Z",
   resolved_query:{timezone:"UTC",endpoint:{mode:"all"},provider:{mode:"all"},model:{mode:"all"},source:"utc"},
   today:"2026-11-02",
   coverage_started:"2026-11-01",
   retention_days,
   max_filter_groups:null,
   days:["2026-11-01","2026-11-02"].map(date=>({
    date,logical_requests:1,counts_availability:"available",known_tokens,
    coverage:"complete",filter_coverage:"complete",detail_state:"summary_only",drill:null,approx:false,
   })),
   source:"utc",
   timezone:"UTC",
   stats_version:1,
   data_version:"v1",
  });
  expect(decodeUsageCalendar(calendar(400)).retention_days).toBe(400);
  const current=decodeUsageCalendar(calendar(1000));
  expect(current.retention_days).toBe(1000);
  const legacy={...calendar(400),source:"legacy",timezone:null,resolved_query:{...calendar(400).resolved_query,source:"legacy"}};
  expect(decodeUsageCalendar(legacy).retention_days).toBe(400);
  expect(()=>decodeUsageCalendar({...legacy,retention_days:1000})).toThrow();
  for(const value of [401,999,1001]) expect(()=>decodeUsageCalendar(calendar(value))).toThrow();
 });

});

import { calendarSeries,type UsageCalendar } from "../src/control/usage-calendar";
import {usageHeatmap} from "../src/control/usage-display";
it("does not recompute an overflowing combined token total",()=>{
 const metric=(value:number|null,availability="available")=>({value,availability,known_samples:1,candidate_samples:1,unknown_samples:0});
 const calendar={days:[{date:"2026-11-02",logical_requests:1,counts_availability:"available",input:metric(Number.MAX_SAFE_INTEGER),output:metric(2),known_tokens:metric(null,"numeric_unavailable"),coverage:"complete",filter_coverage:"complete",detail_state:"summary_only",drill:null}]} as unknown as UsageCalendar;
 const grid=usageHeatmap(calendarSeries(calendar),"tokens","UTC",true);
 expect(grid.rows[0]!.days[52]!.cell!.unknown).toBe(true);expect(grid.peak).toBeNull();
});
