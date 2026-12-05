import { describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import PelicanTestFields from '../PelicanTestFields.vue'
import { CANDY_PROMPT } from '@/utils/intelligenceTest'
vi.mock('vue-i18n', async () => ({ ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'), useI18n: () => ({ t: (key: string) => key }) }))
const SelectStub = { name: 'Select', props: ['modelValue', 'options'], emits: ['update:modelValue'], template: '<div class="select-stub" />' }
const config = { question_kind: 'pelican' as const, prompt: 'draw a pelican', reasoning_effort: 'high', parallel_count: 4 }
function render(modelValue: Record<string, unknown> = config) {
  return mount(PelicanTestFields, { props: { modelValue: modelValue as any }, global: { stubs: { Select: SelectStub, TextArea: true, Input: true } } })
}
describe('PelicanTestFields question kinds', () => {
  it('offers only supported question kinds and ignores removed probe selection', async () => {
    const wrapper = render()
    expect(wrapper.find('text-area-stub').exists()).toBe(true)
    const question = wrapper.findAllComponents(SelectStub)[0]
    expect(question.props('options').map((o: { value: string }) => o.value)).toEqual(['candy', 'pelican'])
    question.vm.$emit('update:modelValue', 'state_probe')
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
    wrapper.unmount()
  })
  it('keeps question fields available when switching to candy', async () => {
    const wrapper = render()
    expect(wrapper.find('[data-testid="state-probe-hint"]').exists()).toBe(false)
    expect(wrapper.find('text-area-stub').exists()).toBe(true)
    expect(wrapper.findAllComponents(SelectStub)).toHaveLength(2)
    wrapper.findAllComponents(SelectStub)[0].vm.$emit('update:modelValue', 'candy')
    expect(wrapper.emitted('update:modelValue')?.[0]?.[0]).toMatchObject({ question_kind: 'candy', prompt: CANDY_PROMPT })
    wrapper.unmount()
  })
})
