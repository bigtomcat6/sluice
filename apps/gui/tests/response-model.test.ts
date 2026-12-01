// @vitest-environment jsdom
import { expect, it } from 'vitest';
import { mount } from '@vue/test-utils';
import { decodeHistoryDetail } from '../src/control/history-client';
import RequestDecision from '../src/components/RequestDecision.vue';
import { requestFixture } from './control/test-fixtures';

const baseDetail = () => ({
  request: { ...requestFixture(), upstream_model: 'sent-model' },
  decision: {version:1,state:'unavailable',admitted_provider:'',selected_provider:'',config_revision:'',selected_generation:'0',source:'unknown',group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]},
  attempts: [], skips: [], attempt_usage: null, dispatch_started: null,
});

it('shows the sent and upstream-declared model with a difference notice in request details', () => {
  const detail = decodeHistoryDetail({...baseDetail(), response_model:{returned_model:'returned-v2',conflicting_model:'',state:'different',private_field:'DO_NOT_RETAIN'}});
  expect(JSON.stringify(detail)).not.toContain('DO_NOT_RETAIN');
  const w = mount(RequestDecision, {props:{detail}});
  const model = w.get('[aria-label="上游返回型号"]');
  expect(model.text()).toContain('sent-model');
  expect(model.text()).toContain('returned-v2');
  expect(model.text()).toContain('与发送型号不同');
  expect(model.text()).toContain('不能据此验证实际运行的模型');
  w.unmount();
});

it('distinguishes unrecorded, missing, matched, invalid and conflicting model declarations', () => {
  for (const [observation, text] of [
    [undefined,'未记录返回型号'],
    [{returned_model:'',conflicting_model:'',state:'missing'},'上游未返回型号'],
    [{returned_model:'sent-model',conflicting_model:'',state:'match'},'与发送型号一致'],
    [{returned_model:'',conflicting_model:'',state:'invalid'},'返回型号字段无效'],
    [{returned_model:'sent-model',conflicting_model:'other-model',state:'conflict'},'流中返回了多个型号'],
  ] as const) {
    const detail=decodeHistoryDetail({...baseDetail(),response_model:observation});
    const w=mount(RequestDecision,{props:{detail}});
    expect(w.get('[aria-label="上游返回型号"]').text()).toContain(text);
    if(observation?.state==='conflict')expect(w.text()).toContain('other-model');
    w.unmount();
  }
});

it('renders each failover attempt against its own sent model', () => {
  const attempt={number:1,provider:'a',model:'m',upstream_model:'first-sent',config_revision:'b'.repeat(64),reason:'initial',started_at_ms:1000,finished_at_ms:2000,recovered_at_ms:null,ttft_ms:0,upstream_status:200,status:'failed',error_code:null,downstream_commit_state:'yes',prompt_tokens:null,cached_tokens:null,output_tokens:null,usage_state:null,dispatch_started:null};
  const detail=decodeHistoryDetail({...baseDetail(),attempts:[
    {...attempt,response_model:{returned_model:'first-returned',conflicting_model:'',state:'different'}},
    {...attempt,number:2,provider:'b',upstream_model:'second-sent',response_model:{returned_model:'second-sent',conflicting_model:'',state:'match'}},
  ]});
  const w=mount(RequestDecision,{props:{detail}}),rows=w.findAll('section[aria-label="全部尝试"] ol > li');
  expect(rows[0].text()).toContain('first-returned');
  expect(rows[0].text()).toContain('与发送型号不同');
  expect(rows[1].text()).toContain('second-sent');
  expect(rows[1].text()).toContain('与发送型号一致');
  w.unmount();
});

it('rejects malformed declaration metadata without substituting a configured model', () => {
  for(const response_model of [
    {returned_model:'x'.repeat(257),conflicting_model:'',state:'different'},
    {returned_model:'bad\nname',conflicting_model:'',state:'different'},
    {returned_model:'',conflicting_model:'',state:'match'},
    {returned_model:'m',conflicting_model:'m',state:'conflict'},
    {returned_model:'m',conflicting_model:'',state:'verified'},
  ])expect(()=>decodeHistoryDetail({...baseDetail(),response_model})).toThrow();
});
