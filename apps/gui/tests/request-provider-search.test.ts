// @vitest-environment jsdom
import { expect, it } from 'vitest';
import { mount } from '@vue/test-utils';
import Requests from '../src/pages/Requests.vue';
import { requestFixture, hotSnapshotFixture } from './control/test-fixtures';

it.each(['inflight', 'completed', 'failed'] as const)('searches admitted and actual providers for %s requests', async status => {
  const row = { ...requestFixture(), status, provider: 'admitted-a', active_provider: 'backup-b', ...(status === 'completed' ? { effective_provider: 'backup-b' } : {}) };
  const wrapper = mount(Requests, { props: { snapshot: { ...hotSnapshotFixture(), recent_requests: [row] } } });
  try {
    expect(wrapper.get('[data-request]').text()).toContain('backup-b');
    for (const provider of ['backup-b', 'admitted-a']) {
      await wrapper.get('input[type="search"]').setValue(provider);
      expect(wrapper.findAll('[data-request]')).toHaveLength(1);
    }
    await wrapper.get('input[type="search"]').setValue('unrelated-provider');
    expect(wrapper.findAll('[data-request]')).toHaveLength(0);
  } finally { wrapper.unmount(); }
});
