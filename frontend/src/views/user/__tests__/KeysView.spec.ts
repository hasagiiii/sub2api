import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { nextTick } from 'vue'

import type { ApiKey, Group } from '@/types'
import { keysAPI } from '@/api'
import KeysView from '../KeysView.vue'

const {
  listKeys,
  updateKey,
  getPublicSettings,
  getDashboardApiKeysUsage,
  getAvailableGroups,
  getUserGroupRates,
  showError,
  showSuccess,
  copyToClipboard,
  isCurrentStep,
  nextStep,
  createKey,
  listOrganizationSubscriptions,
  listUserSubscriptions,
  getSubscriptionFallback,
} = vi.hoisted(() => ({
  listKeys: vi.fn(),
  updateKey: vi.fn(),
  getPublicSettings: vi.fn(),
  getDashboardApiKeysUsage: vi.fn(),
  getAvailableGroups: vi.fn(),
  getUserGroupRates: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
  copyToClipboard: vi.fn(),
  isCurrentStep: vi.fn(),
  nextStep: vi.fn(),
  createKey: vi.fn(),
  listOrganizationSubscriptions: vi.fn(),
  listUserSubscriptions: vi.fn(),
  getSubscriptionFallback: vi.fn(),
}))

const messages: Record<string, string> = {
  'common.add': 'Add',
  'common.edit': 'Edit',
  'common.actions': 'Actions',
  'common.name': 'Name',
  'common.refresh': 'Refresh',
  'common.status': 'Status',
  'keys.apiKey': 'API Key',
  'keys.allGroups': 'All Groups',
  'keys.allStatus': 'All Status',
  'keys.columnSettings': 'Column Settings',
  'keys.createKey': 'Create API Key',
  'keys.created': 'Created',
  'keys.expiresAt': 'Expires',
  'keys.group': 'Group',
  'keys.normalGroupLabel': 'Regular groups',
  'keys.id': 'ID',
  'keys.currentConcurrency': 'Current Concurrency',
  'keys.lastUsedAt': 'Last Used',
  'keys.lastUsedIP': 'Last Used IP',
  'keys.rateLimitColumn': 'Rate Limit',
  'keys.searchPlaceholder': 'Search name or key...',
  'keys.status.active': 'Active',
  'keys.status.expired': 'Expired',
  'keys.status.inactive': 'Inactive',
  'keys.status.quota_exhausted': 'Quota exhausted',
  'keys.usage': 'Usage',
  'keys.fallbackGroupsLabel': 'Fallback groups',
  'keys.selectFallbackGroup': 'Add fallback',
  'keys.fallbackGroupsSelectPrimary': 'Select a primary group first',
  'keys.fallbackGroupsEmpty': 'No same-platform fallback groups',
  'keys.orgSubscriptionLabel': 'Enterprise Subscription',
  'keys.poolLabel': 'Subscription plan',
  'keys.poolBadge': 'Subscription plan',
  'keys.poolSubscription': 'Subscription quota',
  'keys.poolPlanLabel': 'Subscription: {name}',
  'keys.poolPlanDescription': 'This group belongs to {name} subscription plan and is charged against the subscription plan.',
  'keys.poolHint': 'Charge-to-plan hint',
  'keys.poolRequired': 'Please select a subscription plan',
  'keys.groupRequired': 'Please select a group',
  'keys.orgSubscriptionNone': 'None (use personal group)',
  'keys.orgSubscriptionHint': 'Enterprise subscription hint',
  'keys.preferCompanyBalanceLabel': 'Prefer company balance',
  'keys.preferCompanyBalanceHint': 'Uses company balance first.',
  'keys.statusLabel': 'Status',
  'keys.orgSubscriptionType.monthly': 'Monthly',
}

vi.mock('@/api', () => ({
  keysAPI: {
    list: listKeys,
    create: createKey,
    update: updateKey,
    delete: vi.fn(),
    toggleStatus: vi.fn(),
    listOrganizationSubscriptions,
    listUserSubscriptions,
  },
  organizationAPI: {
    getSubscriptionFallback,
  },
  authAPI: {
    getPublicSettings,
  },
  usageAPI: {
    getDashboardApiKeysUsage,
  },
  userGroupsAPI: {
    getAvailable: getAvailableGroups,
    getUserGroupRates,
  },
}))

vi.mock('vue-router', () => ({
  useRoute: () => ({ query: {} }),
  useRouter: () => ({ replace: vi.fn() }),
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError,
    showSuccess,
  }),
}))

vi.mock('@/stores/onboarding', () => ({
  useOnboardingStore: () => ({
    isCurrentStep,
    nextStep,
  }),
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({
    copyToClipboard,
  }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      // 支持 {name} 插值：带参数的文案若原样返回占位符，断言就失去意义。
      t: (key: string, params?: Record<string, unknown>) => {
        const template = messages[key] ?? key
        if (!params) return template
        return template.replace(/\{(\w+)\}/g, (match, name) =>
          params[name] === undefined ? match : String(params[name])
        )
      },
    }),
  }
})

const createApiKey = (): ApiKey => ({
  id: 1,
  user_id: 1,
  key: 'sk-test-key',
  name: 'test-key',
  group_id: null,
  fallback_group_ids: [],
  organization_subscription_id: null,
  status: 'active',
  ip_whitelist: [],
  ip_blacklist: [],
  last_used_at: null,
  last_used_ip: null,
  quota: 0,
  quota_used: 0,
  expires_at: null,
  created_at: '2026-06-27T00:00:00Z',
  updated_at: '2026-06-27T00:00:00Z',
  current_concurrency: 3,
  rate_limit_5h: 0,
  rate_limit_1d: 0,
  rate_limit_7d: 0,
  usage_5h: 0,
  usage_1d: 0,
  usage_7d: 0,
  window_5h_start: null,
  window_1d_start: null,
  window_7d_start: null,
  reset_5h_at: null,
  reset_1d_at: null,
  reset_7d_at: null,
})

const createGroup = (overrides: Partial<Group>): Group => ({
  id: 1,
  name: 'OpenAI primary',
  description: null,
  platform: 'openai',
  rate_multiplier: 1,
  is_exclusive: false,
  status: 'active',
  subscription_type: 'standard',
  daily_limit_usd: null,
  weekly_limit_usd: null,
  monthly_limit_usd: null,
  allow_image_generation: true,
  allow_batch_image_generation: true,
  image_rate_independent: false,
  image_rate_multiplier: 1,
  batch_image_discount_multiplier: 1,
  batch_image_hold_multiplier: 1,
  image_price_1k: null,
  image_price_2k: null,
  image_price_4k: null,
  video_rate_independent: false,
  video_rate_multiplier: 1,
  video_price_480p: null,
  video_price_720p: null,
  video_price_1080p: null,
  web_search_price_per_call: null,
  peak_rate_enabled: false,
  peak_start: '',
  peak_end: '',
  peak_rate_multiplier: 1,
  claude_code_only: false,
  fallback_group_id: null,
  fallback_group_id_on_invalid_request: null,
  allow_live: false,
  require_oauth_only: false,
  require_privacy_set: false,
  kiro_auto_sticky_enabled: false,
  kiro_sticky_session_ttl_seconds: 0,
  kiro_cache_emulation_enabled: false,
  kiro_cache_emulation_ratio: 0,
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
  ...overrides,
})

const AppLayoutStub = {
  template: '<div><slot /></div>',
}

const TablePageLayoutStub = {
  template: `
    <div>
      <slot name="filters" />
      <slot name="actions" />
      <slot name="table" />
      <slot name="pagination" />
    </div>
  `,
}

const DataTableStub = {
  name: 'DataTable',
  props: { columns: Array, data: Array, selectedKeys: Array, selectable: Boolean, loading: Boolean },
  emits: ['sort', 'update:selectedKeys'],
  template: `
    <div>
      <div data-test="columns">{{ columns.map((col) => col.key).join(',') }}</div>
      <div data-test="columns-meta">{{ JSON.stringify(columns.map((col) => ({ key: col.key, sortable: !!col.sortable }))) }}</div>
      <button data-test="sort-current-concurrency" @click="$emit('sort', 'current_concurrency', 'asc')">
        Sort Current Concurrency
      </button>
      <div v-for="row in data" :key="row.id">
        <div
          v-if="columns.some((col) => col.key === 'id')"
          data-test="key-id"
        >
          <slot name="cell-id" :value="row.id" :row="row" />
        </div>
        <slot name="cell-name" :value="row.name" :row="row" />
        <div data-test="group-cell">
          <slot name="cell-group" :value="row.group" :row="row" />
        </div>
        <slot name="cell-actions" :row="row" />
        <div data-test="current-concurrency">
          <slot name="cell-current_concurrency" :value="row.current_concurrency" :row="row" />
        </div>
        <slot name="cell-actions" :row="row" />
        <div data-test="usage">
          <slot name="cell-usage" :row="row" />
        </div>
        <div
          v-if="columns.some((col) => col.key === 'last_used_ip')"
          data-test="last-used-ip"
        >
          <slot name="cell-last_used_ip" :value="row.last_used_ip" :row="row" />
        </div>
      </div>
      <slot name="empty" />
    </div>
  `,
}

const SelectStub = {
  name: 'Select',
  props: ['modelValue', 'options'],
  emits: ['update:modelValue'],
  template: '<select :value="modelValue" @change="$emit(\'update:modelValue\', $event.target.value)"><option v-for="option in options" :key="option.value" :value="option.value">{{ option.label }}</option></select>',
}

const BaseDialogStub = {
  props: ['show', 'title'],
  emits: ['close'],
  template: '<section v-if="show" role="dialog" data-test="base-dialog"><button data-test="close-dialog" @click="$emit(\'close\')">Close</button><slot /><slot name="footer" /></section>',
}

const SearchInputStub = {
  name: 'SearchInput',
  props: ['modelValue'],
  emits: ['update:modelValue', 'search'],
  template: '<input :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />',
}

const PaginationStub = {
  name: 'Pagination',
  props: ['page', 'total', 'pageSize'],
  emits: ['update:page', 'update:pageSize'],
  template: `
    <div>
      <button data-test="page-size-50" @click="$emit('update:pageSize', 50)">50</button>
      <button data-test="page-2" @click="$emit('update:page', 2)">Page 2</button>
    </div>
  `,
}

const IconStub = {
  props: ['name'],
  template: '<span data-test="icon">{{ name }}</span>',
}

const mountView = async (stubTeleport = true) => {
  const wrapper = mount(KeysView, {
    global: {
      stubs: {
        AppLayout: AppLayoutStub,
        TablePageLayout: TablePageLayoutStub,
        DataTable: DataTableStub,
        Pagination: PaginationStub,
        BaseDialog: BaseDialogStub,
        ConfirmDialog: true,
        EmptyState: true,
        Select: SelectStub,
        SearchInput: SearchInputStub,
        Icon: IconStub,
        UseKeyModal: true,
        BulkEditKeysModal: true,
        EndpointPopover: true,
        GroupBadge: true,
        GroupOptionItem: true,
        Teleport: stubTeleport,
      },
    },
  })
  await flushPromises()
  await nextTick()
  return wrapper
}

const visibleColumnKeys = (wrapper: VueWrapper) =>
  wrapper.get('[data-test="columns"]').text().split(',').filter(Boolean)

const visibleColumnMeta = (wrapper: VueWrapper): Array<{ key: string; sortable: boolean }> =>
  JSON.parse(wrapper.get('[data-test="columns-meta"]').text())

const getButtonByText = (wrapper: VueWrapper, text: string) => {
  const button = wrapper.findAll('button').find((item) => item.text().includes(text))
  if (!button) {
    throw new Error(`Button not found: ${text}`)
  }
  return button
}

const openCreateForm = async (wrapper: VueWrapper, primaryGroupId: number) => {
  await getButtonByText(wrapper, 'Create API Key').trigger('click')
  await nextTick()
  const primarySelect = wrapper.findComponent('[data-tour="key-form-group"]')
  await primarySelect.vm.$emit('update:modelValue', primaryGroupId)
  await nextTick()
  return primarySelect
}

const addFallbackFromSelect = async (wrapper: VueWrapper, groupId: number) => {
  const fallbackSelect = wrapper.findComponent('[data-test="fallback-group-select"]')
  await fallbackSelect.vm.$emit('update:modelValue', groupId)
  await nextTick()
  await wrapper.get('[data-test="fallback-add"]').trigger('click')
  await nextTick()
}

describe('user KeysView column settings', () => {
  beforeEach(() => {
    localStorage.clear()

    listKeys.mockReset()
    updateKey.mockReset()
    vi.mocked(keysAPI.create).mockReset()
    getPublicSettings.mockReset()
    getDashboardApiKeysUsage.mockReset()
    getAvailableGroups.mockReset()
    getUserGroupRates.mockReset()
    showError.mockReset()
    showSuccess.mockReset()
    copyToClipboard.mockReset()
    isCurrentStep.mockReset()
    nextStep.mockReset()
    createKey.mockReset()
    updateKey.mockReset()
    listOrganizationSubscriptions.mockReset()
    listUserSubscriptions.mockReset()
    getSubscriptionFallback.mockReset()

    listKeys.mockResolvedValue({
      items: [createApiKey()],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    getPublicSettings.mockResolvedValue({})
    getDashboardApiKeysUsage.mockResolvedValue({ stats: {} })
    getAvailableGroups.mockResolvedValue([])
    getUserGroupRates.mockResolvedValue({})
    listOrganizationSubscriptions.mockResolvedValue([])
    listUserSubscriptions.mockResolvedValue([])
    getSubscriptionFallback.mockResolvedValue({ auto_switch_enabled: true, candidates: [] })
    createKey.mockResolvedValue(createApiKey())
    updateKey.mockResolvedValue(createApiKey())
    isCurrentStep.mockReturnValue(false)
  })

  it.each([
    { platform: 'openai', choice: 'codexHttp', app: 'codex', webSocket: false },
    { platform: 'openai', choice: 'codexWebSocket', app: 'codex', webSocket: true },
    { platform: 'antigravity', choice: 'geminiCli', app: 'gemini', webSocket: undefined },
  ])('imports a $platform key to CC Switch after choosing $choice', async ({ platform, choice, app, webSocket }) => {
    listKeys.mockResolvedValueOnce({
      items: [{ ...createApiKey(), group_id: 1, group: { id: 1, name: 'Test group', platform } }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    const wrapper = await mountView()
    const open = vi.spyOn(window, 'open').mockReturnValue(null)

    try {
      const importButton = getButtonByText(wrapper, 'keys.importToCcSwitch')
      await importButton.trigger('click')
      expect(wrapper.find('[role="dialog"]').exists()).toBe(true)
      await wrapper.get('[data-test="close-dialog"]').trigger('click')
      expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
      expect(open).not.toHaveBeenCalled()

      await importButton.trigger('click')
      await getButtonByText(wrapper, `keys.ccsClientSelect.${choice}`).trigger('click')
      expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
      expect(open).toHaveBeenCalledTimes(1)
      expect(open).toHaveBeenCalledWith(expect.stringMatching(/^ccswitch:\/\/v1\/import\?/), '_self')
      const params = new URL(open.mock.calls[0][0] as string).searchParams
      expect(params.get('app')).toBe(app)

      if (webSocket === undefined) {
        expect(params.get('endpoint')).toBe(`${window.location.origin}/antigravity`)
        expect(params.has('config')).toBe(false)
      } else {
        const { config } = JSON.parse(atob(params.get('config') || '')) as { config: string }
        const [, provider] = config.split('[model_providers.sub2api]\n')
        expect(provider).toContain(`\nsupports_websockets = ${webSocket}\n`)
        expect(provider).toContain(`base_url = "${window.location.origin}"`)
        expect(provider).toContain('experimental_bearer_token = "sk-test-key"')
      }
    } finally {
      open.mockRestore()
      wrapper.unmount()
    }
  })

  it.each([
    { choice: 'claudeCode', app: 'claude' },
    { choice: 'codexHttp', app: 'codex' },
    { choice: 'geminiCli', app: 'gemini' },
  ])('imports a composite key to CC Switch as $app after choosing $choice', async ({ choice, app }) => {
    listKeys.mockResolvedValueOnce({
      items: [{ ...createApiKey(), group_id: 1, group: { id: 1, name: 'Composite group', platform: 'composite' } }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    const wrapper = await mountView()
    const open = vi.spyOn(window, 'open').mockReturnValue(null)

    try {
      await getButtonByText(wrapper, 'keys.importToCcSwitch').trigger('click')
      expect(wrapper.find('[role="dialog"]').exists()).toBe(true)
      expect(open).not.toHaveBeenCalled()
      const dialogText = wrapper.get('[role="dialog"]').text()
      expect(dialogText).toContain('keys.ccsClientSelect.claudeCode')
      expect(dialogText).toContain('keys.ccsClientSelect.codexHttp')
      expect(dialogText).toContain('keys.ccsClientSelect.geminiCli')
      expect(dialogText).not.toContain('keys.ccsClientSelect.codexWebSocket')

      await getButtonByText(wrapper, `keys.ccsClientSelect.${choice}`).trigger('click')
      expect(wrapper.find('[role="dialog"]').exists()).toBe(false)
      expect(open).toHaveBeenCalledTimes(1)
      const params = new URL(open.mock.calls[0][0] as string).searchParams
      expect(params.get('app')).toBe(app)

      if (app === 'claude' || app === 'gemini') {
        expect(params.get('endpoint')).toBe(window.location.origin)
        expect(params.has('config')).toBe(false)
      } else {
        const { config } = JSON.parse(atob(params.get('config') || '')) as { config: string }
        const [, provider] = config.split('[model_providers.sub2api]\n')
        expect(provider).toContain('\nsupports_websockets = false\n')
        expect(provider).toContain(`base_url = "${window.location.origin}"`)
      }
    } finally {
      open.mockRestore()
      wrapper.unmount()
    }
  })

  it.each([
    { initialStatus: 'quota_exhausted', status: 'active', formStatus: 'active' },
    { initialStatus: 'inactive', status: 'inactive', formStatus: 'inactive' },
    { initialStatus: 'active', status: 'active', formStatus: 'inactive' },
  ] as const)('syncs quota reset from $initialStatus to $status with form status $formStatus', async ({ initialStatus, status, formStatus }) => {
    const key: ApiKey = {
      ...createApiKey(), group_id: 1, quota: 10, quota_used: 10,
      status: initialStatus,
    }
    listKeys.mockResolvedValueOnce({ items: [key], total: 1, page: 1, page_size: 20, pages: 1 })
    updateKey.mockResolvedValue({ ...key, status, quota_used: 0 })
    const wrapper = await mountView()
    await getButtonByText(wrapper, 'Edit').trigger('click')
    await wrapper.get('[data-tour="key-form-name"]').setValue('Unsaved name')
    const statusSelect = wrapper.findAllComponents({ name: 'Select' })
      .find((select) => select.props('options').length === 2 &&
        select.props('options')[0].value === 'active')!
    statusSelect.vm.$emit('update:modelValue', 'inactive')
    await wrapper.get('button[title="keys.resetQuotaUsed"]').trigger('click')
    const confirmation = wrapper.findAllComponents({ name: 'ConfirmDialog' })
      .find((dialog) => dialog.props('title') === 'keys.resetQuotaTitle')!
    confirmation.vm.$emit('confirm')
    await flushPromises()

    expect(updateKey).toHaveBeenNthCalledWith(1, key.id, { reset_quota: true })
    expect(wrapper.findComponent({ name: 'DataTable' }).props('data')[0])
      .toMatchObject({ status, quota_used: 0 })
    expect(statusSelect.props('modelValue')).toBe(formStatus)
    expect((wrapper.get('[data-tour="key-form-name"]').element as HTMLInputElement).value)
      .toBe('Unsaved name')

    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(updateKey).toHaveBeenNthCalledWith(2, key.id, expect.objectContaining({ name: 'Unsaved name', status: formStatus }))
    wrapper.unmount()
  })

  it('uses the default API key columns with low-frequency columns hidden', async () => {
    const wrapper = await mountView()

    expect(visibleColumnKeys(wrapper)).toEqual([
      'name',
      'key',
      'group',
      'current_concurrency',
      'usage',
      'expires_at',
      'status',
      'created_at',
      'actions',
    ])
    expect(visibleColumnKeys(wrapper)).not.toContain('rate_limit')
    expect(visibleColumnKeys(wrapper)).not.toContain('last_used_at')
    expect(visibleColumnKeys(wrapper)).not.toContain('last_used_ip')
    expect(visibleColumnKeys(wrapper)).not.toContain('id')
  })

  it('marks enterprise subscriptions in the API key group cell', async () => {
    const enterpriseGroup = createGroup({ id: 99, name: 'Enterprise Group' })
    const personalGroup = createGroup({ id: 1, name: 'Personal Group' })
    listKeys.mockResolvedValueOnce({
      items: [
        {
          ...createApiKey(),
          id: 1,
          name: 'enterprise-key',
          group_id: enterpriseGroup.id,
          group: enterpriseGroup,
          organization_subscription_id: 90,
        },
        {
          ...createApiKey(),
          id: 2,
          name: 'personal-key',
          group_id: personalGroup.id,
          group: personalGroup,
        },
      ],
      total: 2,
      page: 1,
      page_size: 20,
      pages: 1,
    })

    const wrapper = await mountView()
    const groupCells = wrapper.findAll('[data-test="group-cell"]')
    // 需求：企业订阅密钥不再单独显示"企业订阅"文字 badge，
    // 而是把 GroupBadge 右侧的"订阅"两字替换为"企业订阅"。
    const legacyBadges = groupCells.flatMap(groupCell =>
      groupCell.findAll('[data-test="enterprise-subscription-badge"]')
    )
    expect(legacyBadges).toHaveLength(0)

    // 企业订阅密钥所在行的 GroupBadge 应该带 subscription-label-override="企业订阅"
    // （测试用 en locale，即 "Enterprise Subscription"）。个人密钥行不带该 override。
    const enterpriseGroupCell = groupCells[0]
    const enterpriseGroupBadge = enterpriseGroupCell.find('group-badge-stub')
    expect(enterpriseGroupBadge.exists()).toBe(true)
    // Vue-test-utils stub 会把 camelCase prop 序列化成全小写 attribute
    expect(enterpriseGroupBadge.attributes('subscriptionlabeloverride')).toBe('Enterprise Subscription')

    const personalGroupCell = groupCells[1]
    const personalGroupBadge = personalGroupCell.find('group-badge-stub')
    expect(personalGroupBadge.exists()).toBe(true)
    // 非企业订阅行应传空/未定义，不显示"企业订阅"
    expect(personalGroupBadge.attributes('subscriptionlabeloverride')).toBeUndefined()

    // 自动切换 badge（以及其右侧的问号帮助）只在企业订阅行出现
    expect(enterpriseGroupCell.find('[data-test="auto-switch-badge"]').exists()).toBe(true)
    expect(enterpriseGroupCell.find('[data-test="auto-switch-help"]').exists()).toBe(true)
    expect(personalGroupCell.find('[data-test="auto-switch-badge"]').exists()).toBe(false)
    expect(personalGroupCell.find('[data-test="auto-switch-help"]').exists()).toBe(false)
  })

  it('shows the auto-switch tooltip only for the hovered key and uses plan names', async () => {
    const enterpriseGroup = createGroup({ id: 99, name: 'Enterprise Group' })
    listKeys.mockResolvedValueOnce({
      items: [
        { ...createApiKey(), id: 1, group_id: enterpriseGroup.id, group: enterpriseGroup, organization_subscription_id: 90 },
        { ...createApiKey(), id: 2, group_id: enterpriseGroup.id, group: enterpriseGroup, organization_subscription_id: 90 },
      ],
      total: 2,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listOrganizationSubscriptions.mockResolvedValue([{
      id: 90,
      organization_id: 8,
      plan_id: 3017,
      plan_name: '企业套餐',
      group_id: enterpriseGroup.id,
      group_name: enterpriseGroup.name,
      platform: 'openai',
      subscription_type: 'monthly',
      rate_multiplier: 0.2,
      status: 'active',
    }])
    getSubscriptionFallback.mockResolvedValue({
      auto_switch_enabled: true,
      candidates: [{
        id: 3018,
        plan_name: '备用套餐',
        group_name: '备用分组',
        platform: 'openai',
        subscription_type: 'monthly',
        rate_multiplier: 0.3,
      }],
    })

    const wrapper = await mountView(false)
    const triggers = wrapper.findAll('[data-test="auto-switch-trigger"]')
    const helpCells = wrapper.findAll('[data-test="auto-switch-help"]')
    expect(helpCells).toHaveLength(2)
    const visiblePopovers = (selector: string) => Array.from(document.querySelectorAll(selector))
      .filter(element => (element.closest('[role="tooltip"]') as HTMLElement).style.display !== 'none')

    expect(visiblePopovers('[data-test="fallback-subscription-chain"]')).toHaveLength(0)
    await triggers[0].trigger('mouseenter')
    await flushPromises()
    await nextTick()

    const chains = visiblePopovers('[data-test="fallback-subscription-chain"]')
    expect(chains).toHaveLength(1)
    // The popup escapes the clipped group cell and uses the same tags as the edit form.
    expect(wrapper.element.contains(chains[0])).toBe(false)
    expect(chains[0].closest('[role="tooltip"]')?.classList.contains('fixed')).toBe(true)
    const badgeNames = Array.from(chains[0].querySelectorAll('group-badge-stub')).map(badge => badge.getAttribute('name'))
    expect(badgeNames).toEqual(['企业套餐', '备用套餐'])
    expect(getSubscriptionFallback).toHaveBeenCalledWith(90)
    expect(wrapper.get('[data-test="auto-switch-badge"]').element.closest('[data-test="group-selector-trigger"]')).toBeNull()

    await triggers[0].trigger('mouseleave')
    expect(visiblePopovers('[data-test="fallback-subscription-chain"]')).toHaveLength(0)
    await helpCells[0].trigger('mouseenter')
    const help = visiblePopovers('[data-test="auto-switch-tooltip"]')
    expect(help).toHaveLength(1)
    expect(help[0].textContent).toBe('organization.settings.autoSwitchSubscription.description')
    expect(wrapper.element.contains(help[0])).toBe(false)
    await helpCells[0].trigger('mouseleave')
    expect(visiblePopovers('[data-test="auto-switch-tooltip"]')).toHaveLength(0)

    await triggers[1].trigger('focusin')
    await flushPromises()
    expect(visiblePopovers('[data-test="fallback-subscription-chain"]')).toHaveLength(1)
    expect(getSubscriptionFallback).toHaveBeenCalledTimes(1)
    await triggers[1].trigger('focusout')
    expect(visiblePopovers('[data-test="fallback-subscription-chain"]')).toHaveLength(0)
    wrapper.unmount()
  })

  it('groups the selector into enterprise, plan and group sections', async () => {
    const personalGroup = createGroup({ id: 1, name: 'Personal Group' })
    const bundledGroup = createGroup({ id: 2, name: 'Bundled Group' })
    const ordinaryGroup = createGroup({ id: 3, name: 'Ordinary Group' })
    getAvailableGroups.mockResolvedValue([personalGroup, bundledGroup, ordinaryGroup])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: personalGroup.id, group: personalGroup }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listOrganizationSubscriptions.mockResolvedValue([{
      id: 90,
      organization_id: 8,
      group_id: 99,
      group_name: 'Enterprise Group',
      platform: 'openai',
      subscription_type: 'monthly',
      rate_multiplier: 0.2,
      status: 'active',
    }])
    // 套餐总项与其覆盖的具体路由分组都会在“订阅套餐”分类中列出；手动分配的
    // 重复分组仍保留在“普通分组”分类中。企业套餐使用相同的套餐项样式。
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_id: 100, plan_name: '图像套餐', group_id: 1, group_ids: [1, 2], status: 'active', expires_at: null },
      { id: 56, plan_id: 101, plan_name: '备用套餐', group_id: 1, group_ids: [1], status: 'active', expires_at: null },
      { id: 57, plan_id: null, group_id: 1, group_ids: [1], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()
    await wrapper.get('[data-test="group-selector-trigger"]').trigger('click')
    await flushPromises()

    // 三类的计费口径不同，必须各自成节并用标题颜色区分。
    expect(wrapper.get('[data-test="org-group-section"]').text()).toBe('Enterprise Subscription')
    expect(wrapper.get('[data-test="plan-group-section"]').text()).toBe('Subscription plan')
    expect(wrapper.get('[data-test="group-group-section"]').text()).toBe('Regular groups')
    expect(wrapper.find('[data-test="org-group-option-badge"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="plan-group-option-badge"]').exists()).toBe(false)

    const options = wrapper.findAll('[data-test="group-selector-option"]')
    expect(options.map(option => option.attributes('data-binding-kind'))).toEqual([
      'org',
      'plan',
      'plan',
      'group',
      'group',
    ])
    // 菜单只选择套餐，具体路由分组由套餐右侧的 Select 处理。
    expect(options[1].find('group-option-item-stub').attributes('name')).toBe('图像套餐')
    expect(options[2].find('group-option-item-stub').attributes('name')).toBe('备用套餐')
    expect(options[3].find('group-option-item-stub').attributes('name')).toBe('Personal Group')
    expect(options[4].find('group-option-item-stub').attributes('name')).toBe('Ordinary Group')
    expect(listOrganizationSubscriptions).toHaveBeenCalledTimes(2)
    expect(listUserSubscriptions).toHaveBeenCalledTimes(2)

    await options[0].trigger('click')
    await flushPromises()
    expect(updateKey).toHaveBeenCalledWith(1, {
      organization_subscription_id: 90,
      user_subscription_id: null,
      fallback_group_ids: [],
    })
  })

  // 即使只有一个套餐覆盖该分组，也要保留订阅分类，让用户明确看到当前可用的扣费来源。
  it('shows the plan section when one plan covers the group', async () => {
    const personalGroup = createGroup({ id: 1, name: 'Personal Group' })
    getAvailableGroups.mockResolvedValue([personalGroup])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: personalGroup.id, group: personalGroup }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_id: 100, group_id: 1, group_ids: [1, 2], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()
    await wrapper.get('[data-test="group-selector-trigger"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-test="plan-group-section"]').text()).toBe('Subscription plan')
    expect(wrapper.find('[data-test="group-group-section"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test="group-selector-option"]')
      .map(option => option.attributes('data-binding-kind'))).toEqual(['plan'])
  })

  // 套餐项同时选择额度池和路由分组，切换到套餐中的另一个分组时两者一起更新。
  it('selects a covered group from the plan route select', async () => {
    const personalGroup = createGroup({ id: 1, name: 'Personal Group' })
    const bundledGroup = createGroup({ id: 2, name: 'Bundled Group' })
    getAvailableGroups.mockResolvedValue([personalGroup, bundledGroup])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: personalGroup.id, group: personalGroup, user_subscription_id: 55 }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_id: 100, group_id: 1, group_ids: [1, 2], status: 'active', expires_at: null },
      { id: 56, plan_id: 101, group_id: 1, group_ids: [1], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()
    const routeSelect = wrapper.get('[data-test="plan-route-select"]')
    expect(routeSelect.findAll('option').map(option => option.text())).toEqual(['Auto', 'Personal Group', 'Bundled Group'])
    await routeSelect.setValue(String(bundledGroup.id))
    await flushPromises()

    expect(updateKey).toHaveBeenCalledWith(1, {
      group_id: 2,
      organization_subscription_id: null,
      user_subscription_id: 55,
      fallback_group_ids: [],
    })
  })

  // 指定了订阅套餐要在列表里标出来：同一分组可能被多个套餐覆盖，不标就无法知道
  // 这把 Key 扣的是哪一份额度。徽标必须带"扣费"字样，否则会和左边的路由分组混成
  // 一片，读起来像这把 Key 还能用在别的分组上。
  it('marks which quota pool a key charges', async () => {
    const primary = createGroup({ id: 1, name: 'Alpha' })
    const bundled = createGroup({ id: 2, name: 'Beta' })
    getAvailableGroups.mockResolvedValue([primary, bundled])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: primary.id, group: primary, user_subscription_id: 55 }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_name: '图像套餐', group_id: 1, group_ids: [1, 2], group_names: ['Alpha', 'Beta'], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()

    const groupCell = wrapper.get('[data-test="group-cell"]')
    // 套餐额度池显示在左侧徽标，具体路由分组由右侧 Select 显示和切换。
    expect(groupCell.findAll('group-badge-stub').map(badge => badge.attributes('name')))
      .toEqual(['Subscription: 图像套餐'])
    expect(groupCell.get('[data-test="plan-route-select"]').find('option:checked').text()).toBe('Alpha')
  })

  // 套餐覆盖的分组不一定都在"用户可绑定的分组"列表里（例如某个专属分组并未授予
  // 该用户）。名称取接口随订阅返回的 group_names，否则会显示成 #5 这样的原始 ID。
  it('names covered groups the local group list does not contain', async () => {
    const primary = createGroup({ id: 4, name: '订阅测试分组' })
    getAvailableGroups.mockResolvedValue([primary])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: 4, group: primary, user_subscription_id: 55 }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_name: '图像套餐', group_id: 4, group_ids: [4, 5], group_names: ['订阅测试分组', '专属分组'], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()

    const groupCell = wrapper.get('[data-test="group-cell"]')
    expect(groupCell.get('group-badge-stub').attributes('name')).toBe('Subscription: 图像套餐')
    expect(groupCell.get('[data-test="plan-route-select"]').findAll('option').map(option => option.text()))
      .toEqual(['Auto', '订阅测试分组'])
  })

  it('opens bulk editing with only selected visible keys', async () => {
    const wrapper = await mountView()
    const table = wrapper.findComponent({ name: 'DataTable' })
    expect(table.props('selectable')).toBe(true)
    table.vm.$emit('update:selectedKeys', [1, 99])
    await nextTick()
    await wrapper.get('[data-test="bulk-edit-keys"]').trigger('click')
    const modal = wrapper.findComponent({ name: 'BulkEditKeysModal' })
    expect(modal.props('show')).toBe(true)
    expect(modal.props('selectedKeys').map((key: ApiKey) => key.id)).toEqual([1])
    wrapper.unmount()
  })

  it.each(['filter', 'page size', 'sort'])('clears selection on %s changes', async (change) => {
    const wrapper = await mountView()
    const table = wrapper.findComponent({ name: 'DataTable' })
    table.vm.$emit('update:selectedKeys', [1])
    await nextTick()
    if (change === 'filter') {
      wrapper.findComponent({ name: 'SearchInput' }).vm.$emit('search')
    } else if (change === 'page size') {
      await wrapper.get('[data-test="page-size-50"]').trigger('click')
    } else {
      table.vm.$emit('sort', 'created_at', 'asc')
    }
    await flushPromises()
    expect(table.props('selectedKeys')).toEqual([])
    expect(wrapper.find('[data-test="bulk-edit-keys"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('removes successful keys from the selection and refreshes the table', async () => {
    listKeys.mockResolvedValue({
      items: [createApiKey(), { ...createApiKey(), id: 2, name: 'Second' }],
      total: 2, pages: 1
    })
    const wrapper = await mountView()
    const table = wrapper.findComponent({ name: 'DataTable' })
    table.vm.$emit('update:selectedKeys', [1, 2])
    await nextTick()
    await wrapper.get('[data-test="bulk-edit-keys"]').trigger('click')
    wrapper.findComponent({ name: 'BulkEditKeysModal' }).vm.$emit('updated', [1])
    await flushPromises()
    expect(listKeys).toHaveBeenCalledTimes(2)
    expect(table.props('selectedKeys')).toEqual([2])
    wrapper.unmount()
  })

  it('drops keys that are no longer visible after a refresh', async () => {
    const wrapper = await mountView()
    const table = wrapper.findComponent({ name: 'DataTable' })
    table.vm.$emit('update:selectedKeys', [1])
    await nextTick()
    listKeys.mockResolvedValue({ items: [], total: 0, pages: 0 })
    await wrapper.get('button[title="Refresh"]').trigger('click')
    await flushPromises()
    expect(table.props('selectedKeys')).toEqual([])
    wrapper.unmount()
  })

  it('shows a hidden column when toggled and persists the preference', async () => {
    const wrapper = await mountView()

    await wrapper.get('button[title="Column Settings"]').trigger('click')
    await getButtonByText(wrapper, 'Rate Limit').trigger('click')
    await nextTick()

    expect(visibleColumnKeys(wrapper)).toContain('rate_limit')
    expect(localStorage.getItem('api-key-hidden-columns')).toBe(
      JSON.stringify(['id', 'last_used_at', 'last_used_ip'])
    )
    expect(localStorage.getItem('api-key-column-settings-version')).toBe('3')
  })

  it('shows the API key ID column when toggled', async () => {
    const wrapper = await mountView()

    await wrapper.get('button[title="Column Settings"]').trigger('click')
    await getButtonByText(wrapper, 'ID').trigger('click')
    await nextTick()

    expect(visibleColumnKeys(wrapper)).toContain('id')
    expect(wrapper.get('[data-test="key-id"]').text()).toBe('#1')
    expect(visibleColumnMeta(wrapper).find((column) => column.key === 'id')?.sortable).toBe(true)
  })

  it('shows the last used IP column when toggled', async () => {
    listKeys.mockResolvedValueOnce({
      items: [{ ...createApiKey(), last_used_ip: '203.0.113.10' }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    const wrapper = await mountView()

    await wrapper.get('button[title="Column Settings"]').trigger('click')
    await getButtonByText(wrapper, 'Last Used IP').trigger('click')
    await nextTick()

    expect(visibleColumnKeys(wrapper)).toContain('last_used_ip')
    expect(wrapper.get('[data-test="last-used-ip"]').text()).toBe('203.0.113.10')
  })

  it('restores column preferences from localStorage on mount', async () => {
    localStorage.setItem('api-key-hidden-columns', JSON.stringify(['group', 'created_at']))
    localStorage.setItem('api-key-column-settings-version', '1')

    const wrapper = await mountView()

    expect(visibleColumnKeys(wrapper)).toEqual([
      'name',
      'key',
      'current_concurrency',
      'usage',
      'rate_limit',
      'expires_at',
      'status',
      'last_used_at',
      'actions',
    ])
    expect(localStorage.getItem('api-key-hidden-columns')).toBe(
      JSON.stringify(['group', 'created_at', 'last_used_ip', 'id'])
    )
    expect(localStorage.getItem('api-key-column-settings-version')).toBe('3')
  })

  it('does not include always-visible columns in the toggleable menu', async () => {
    const wrapper = await mountView()

    await wrapper.get('button[title="Column Settings"]').trigger('click')
    await nextTick()

    const columnMenuText = wrapper.text()
    expect(columnMenuText).toContain('API Key')
    expect(columnMenuText).toContain('ID')
    expect(columnMenuText).toContain('Current Concurrency')
    expect(columnMenuText).toContain('Rate Limit')
    expect(columnMenuText).toContain('Last Used IP')
    expect(columnMenuText).not.toContain('Name')
    expect(columnMenuText).not.toContain('Actions')
  })

  it('renders the current concurrency value', async () => {
    const wrapper = await mountView()

    expect(wrapper.get('[data-test="current-concurrency"]').text()).toBe('3')
  })

  it('marks current concurrency as sortable', async () => {
    const wrapper = await mountView()

    const currentConcurrencyColumn = visibleColumnMeta(wrapper).find(
      (column) => column.key === 'current_concurrency'
    )
    expect(currentConcurrencyColumn?.sortable).toBe(true)
  })

  it.each([
    { key: 'current_concurrency', order: 'asc' },
    { key: 'group', order: 'asc' },
    { key: 'group', order: 'desc' },
  ] as const)('keeps filters and resets pagination and selection when sorting $key $order', async ({ key, order }) => {
    getAvailableGroups.mockResolvedValue([{ id: 42, name: 'OpenAI' }])
    const wrapper = await mountView()

    await wrapper.get('[data-test="page-size-50"]').trigger('click')
    await flushPromises()

    await wrapper.findComponent({ name: 'SearchInput' }).vm.$emit('update:modelValue', 'target')
    await wrapper.findComponent({ name: 'SearchInput' }).vm.$emit('search')
    await flushPromises()

    const selects = wrapper.findAllComponents({ name: 'Select' })
    await selects[0].vm.$emit('update:modelValue', 42)
    await flushPromises()
    await selects[1].vm.$emit('update:modelValue', 'active')
    await flushPromises()

    await wrapper.get('[data-test="page-2"]').trigger('click')
    await flushPromises()
    const table = wrapper.findComponent({ name: 'DataTable' })
    table.vm.$emit('update:selectedKeys', [1])
    await nextTick()
    expect(table.props('selectedKeys')).toEqual([1])
    expect(visibleColumnMeta(wrapper).find((column) => column.key === key)?.sortable).toBe(true)
    listKeys.mockClear()

    table.vm.$emit('sort', key, order)
    await flushPromises()

    expect(table.props('selectedKeys')).toEqual([])
    expect(listKeys).toHaveBeenLastCalledWith(
      1,
      50,
      {
        search: 'target',
        status: 'active',
        group_id: 42,
        sort_by: key,
        sort_order: order,
      },
      expect.objectContaining({ signal: expect.any(AbortSignal) })
    )
  })

  it('offers same-platform subscription and metered fallbacks but hides other platforms', async () => {
    getAvailableGroups.mockResolvedValue([
      createGroup({ id: 1, name: 'OpenAI primary', platform: 'openai', subscription_type: 'subscription' }),
      createGroup({ id: 2, name: 'OpenAI metered', platform: 'openai', subscription_type: 'standard' }),
      createGroup({ id: 3, name: 'OpenAI backup subscription', platform: 'openai', subscription_type: 'subscription' }),
      createGroup({ id: 4, name: 'Anthropic metered', platform: 'anthropic', subscription_type: 'standard' }),
    ])
    const wrapper = await mountView()

    await openCreateForm(wrapper, 1)

    const options = wrapper.findComponent('[data-test="fallback-group-select"]').props('options') as Array<{ value: number }>
    expect(options.map(option => option.value)).toEqual([2, 3])
  })

  it('defaults company balance preference on and places it above status', async () => {
    const wrapper = await mountView()

    await getButtonByText(wrapper, 'Create API Key').trigger('click')
    await nextTick()

    const toggle = wrapper.get('[data-test="prefer-company-balance-toggle"]')
    expect(toggle.attributes('aria-checked')).toBe('true')
    expect(toggle.classes()).toEqual(expect.arrayContaining(['h-5', 'w-9']))
    expect(wrapper.get('[data-test="prefer-company-balance-help"]').exists()).toBe(true)

    await (wrapper.vm as any).closeModals()
    await getButtonByText(wrapper, 'Edit').trigger('click')
    await nextTick()

    const statusField = wrapper.get('[data-test="key-status-field"]')
    const editToggle = wrapper.get('[data-test="prefer-company-balance-toggle"]')
    expect(editToggle.element.compareDocumentPosition(statusField.element) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
  })

  it('keeps the fallback editor visible before primary selection and explains an empty candidate list', async () => {
    getAvailableGroups.mockResolvedValue([
      createGroup({ id: 1, name: 'Only OpenAI group', platform: 'openai' }),
      createGroup({ id: 2, name: 'Anthropic group', platform: 'anthropic' }),
    ])
    const wrapper = await mountView()

    await getButtonByText(wrapper, 'Create API Key').trigger('click')
    await nextTick()
    expect(wrapper.get('[data-test="fallback-groups-editor"]').exists()).toBe(true)
    expect(wrapper.get('[data-test="fallback-select-primary"]').text()).toBe('Select a primary group first')

    const groupSelect = wrapper.findComponent('[data-tour="key-form-group"]')
    await groupSelect.vm.$emit('update:modelValue', 1)
    await nextTick()

    expect(wrapper.get('[data-test="fallback-empty"]').text()).toBe('No same-platform fallback groups')
    expect(wrapper.find('[data-test="fallback-group-select"]').exists()).toBe(false)
  })

  it('adds, reorders, removes, and caps fallback groups at five', async () => {
    getAvailableGroups.mockResolvedValue([
      createGroup({ id: 1, name: 'Primary' }),
      ...[2, 3, 4, 5, 6, 7].map(id => createGroup({ id, name: `Fallback ${id}` })),
    ])
    const wrapper = await mountView()
    await openCreateForm(wrapper, 1)

    await addFallbackFromSelect(wrapper, 2)
    await addFallbackFromSelect(wrapper, 3)
    expect(wrapper.findAll('[data-test="fallback-group-row"]')).toHaveLength(2)

    await wrapper.findAll('[data-test="fallback-move-up"]')[1].trigger('click')
    await wrapper.findAll('[data-test="fallback-remove"]')[1].trigger('click')
    await addFallbackFromSelect(wrapper, 4)
    await addFallbackFromSelect(wrapper, 5)
    await addFallbackFromSelect(wrapper, 6)
    await addFallbackFromSelect(wrapper, 7)

    expect(wrapper.findAll('[data-test="fallback-group-row"]')).toHaveLength(5)
    expect(wrapper.find('[data-test="fallback-group-select"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="fallback-limit"]').exists()).toBe(true)

    await wrapper.get('input[required]').setValue('ordered-key')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(createKey).toHaveBeenCalledWith(
      'ordered-key',
      1,
      undefined,
      [],
      [],
      0,
      undefined,
      { rate_limit_5h: 0, rate_limit_1d: 0, rate_limit_7d: 0 },
      null,
      [3, 4, 5, 6, 7],
      true,
      // 未绑定个人订阅时不传订阅选项。
      undefined
    )
  })

  it('reloads edit order, serializes updates, and displays the list summary', async () => {
    const primary = createGroup({ id: 1, name: 'Primary' })
    const fallback2 = createGroup({ id: 2, name: 'Second' })
    const fallback3 = createGroup({ id: 3, name: 'Third', subscription_type: 'subscription' })
    getAvailableGroups.mockResolvedValue([primary, fallback2, fallback3])
    listKeys.mockResolvedValue({
      items: [{ ...createApiKey(), group_id: 1, group: primary, fallback_group_ids: [3, 2] }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    const wrapper = await mountView()

    expect(wrapper.get('[data-test="fallback-group-summary"]').text()).toBe('1. Third -> 2. Second')
    await getButtonByText(wrapper, 'Edit').trigger('click')
    await nextTick()
    expect(wrapper.findAll('[data-test="fallback-group-row"]')).toHaveLength(2)

    await wrapper.findAll('[data-test="fallback-move-down"]')[0].trigger('click')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(updateKey).toHaveBeenCalledWith(1, expect.objectContaining({ fallback_group_ids: [2, 3] }))
  })

  it('uses the same enterprise binding option as the list selector', async () => {
    const primary = createGroup({ id: 1, name: 'Primary' })
    const fallback = createGroup({ id: 2, name: 'Fallback' })
    getAvailableGroups.mockResolvedValue([primary, fallback])
    listOrganizationSubscriptions.mockResolvedValue([{
      id: 90,
      organization_id: 8,
      organization_name: 'Company',
      group_id: 99,
      group_name: 'Enterprise 0.2x',
      platform: 'openai',
      subscription_type: 'monthly',
      rate_multiplier: 0.2,
      status: 'active',
    }])
    const wrapper = await mountView()
    await openCreateForm(wrapper, 1)
    await addFallbackFromSelect(wrapper, 2)

    const groupSelect = wrapper.findComponent('[data-tour="key-form-group"]')
    expect(groupSelect.props('options')).toContainEqual(expect.objectContaining({
      value: 'org:90',
      label: 'Enterprise 0.2x · Monthly',
      rate: 0.2,
      platform: 'openai',
    }))
    await groupSelect.vm.$emit('update:modelValue', 'org:90')
    await nextTick()

    expect(wrapper.find('[data-test="edit-fallback-panel"]').exists()).toBe(true)
    expect(wrapper.findAll('[data-test="fallback-group-row"]')).toHaveLength(0)
    await wrapper.get('input[required]').setValue('enterprise-key')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()
    expect(createKey).toHaveBeenCalledWith(
      'enterprise-key',
      null,
      undefined,
      [],
      [],
      0,
      undefined,
      { rate_limit_5h: 0, rate_limit_1d: 0, rate_limit_7d: 0 },
      90,
      [],
      true,
      undefined
    )
  })

  it('uses the same plan binding option and exposes its routing groups', async () => {
    getAvailableGroups.mockResolvedValue([
      createGroup({ id: 1, name: 'Alpha' }),
      createGroup({ id: 2, name: 'Beta' }),
      createGroup({ id: 3, name: 'Metered' }),
    ])
    listUserSubscriptions.mockResolvedValue([
      { id: 55, plan_id: 100, plan_name: '图像套餐', group_id: 1, group_ids: [1, 2], status: 'active', expires_at: null },
      { id: 56, plan_id: 101, plan_name: '备用套餐', group_id: 1, group_ids: [1], status: 'active', expires_at: null },
    ])

    const wrapper = await mountView()
    await getButtonByText(wrapper, 'Create API Key').trigger('click')
    await nextTick()

    const groupSelect = wrapper.findComponent('[data-tour="key-form-group"]')
    const options = groupSelect.props('options') as Array<{ value: string | number; label: string; kind?: string }>
    expect(options.filter(option => option.kind === 'group').map(option => option.label))
      .toEqual(['Subscription plan', 'Regular groups'])
    expect(options).toContainEqual(expect.objectContaining({ value: 'plan:55:auto', label: '图像套餐' }))

    await groupSelect.vm.$emit('update:modelValue', 'plan:55:auto')
    await nextTick()
    expect(wrapper.find('[data-test="key-form-route-group"]').exists()).toBe(true)
    await wrapper.findComponent('[data-test="key-form-route-group"]').vm.$emit('update:modelValue', 2)
    await nextTick()

    await wrapper.get('input[required]').setValue('pinned-key')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()

    expect(showError).not.toHaveBeenCalled()
    expect(createKey).toHaveBeenCalledTimes(1)
    const createArgs = createKey.mock.calls[0]
    expect(createArgs[1]).toBe(2)
    expect(createArgs[createArgs.length - 1]).toEqual({ userSubscriptionId: 55 })
  })

  it('still requires a group', async () => {
    getAvailableGroups.mockResolvedValue([createGroup({ id: 1, name: 'Alpha' })])

    const wrapper = await mountView()
    await getButtonByText(wrapper, 'Create API Key').trigger('click')
    await nextTick()

    await wrapper.get('input[required]').setValue('no-group-key')
    await wrapper.get('#key-form').trigger('submit')
    await flushPromises()

    expect(showError).toHaveBeenCalledWith(messages['keys.groupRequired'] ?? 'keys.groupRequired')
    expect(createKey).not.toHaveBeenCalled()
  })

  it('shows the auto-switch explanation immediately when selected while editing', async () => {
    const personalGroup = createGroup({ id: 1, name: 'Personal' })
    listKeys.mockResolvedValueOnce({
      items: [{ ...createApiKey(), group_id: personalGroup.id, group: personalGroup }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1,
    })
    listOrganizationSubscriptions.mockResolvedValue([{
      id: 90,
      organization_id: 8,
      group_id: 99,
      group_name: 'Enterprise Group',
      platform: 'openai',
      subscription_type: 'monthly',
      rate_multiplier: 0.2,
      status: 'active',
    }])

    const wrapper = await mountView()
    await getButtonByText(wrapper, 'Edit').trigger('click')
    await nextTick()

    const groupSelect = wrapper.findComponent('[data-tour="key-form-group"]')
    expect(groupSelect.props('options')).toContainEqual(expect.objectContaining({ value: 'org:90' }))
    await groupSelect.vm.$emit('update:modelValue', 'org:90')
    await nextTick()

    expect(wrapper.find('[data-test="edit-fallback-panel"]').exists()).toBe(true)
    expect(getSubscriptionFallback).toHaveBeenCalledWith(90)
  })

  it('uses the same regular group options in create and edit modes', async () => {
    const groups = [
      createGroup({ id: 1, name: 'OpenAI group', platform: 'openai' }),
      createGroup({ id: 2, name: 'Anthropic group', platform: 'anthropic' }),
    ]
    getAvailableGroups.mockResolvedValue(groups)

    const wrapper = await mountView()
    await getButtonByText(wrapper, 'Create API Key').trigger('click')
    await nextTick()
    const createOptions = wrapper.findComponent('[data-tour="key-form-group"]').props('options') as Array<{ value: unknown }>
    expect(createOptions.filter(option => typeof option.value === 'number').map(option => option.value)).toEqual([1, 2])

    await wrapper.get('[data-test="close-dialog"]').trigger('click')
    await getButtonByText(wrapper, 'Edit').trigger('click')
    await nextTick()
    const editOptions = wrapper.findComponent('[data-tour="key-form-group"]').props('options') as Array<{ value: unknown }>
    expect(editOptions.filter(option => typeof option.value === 'number').map(option => option.value)).toEqual([1, 2])
  })

  describe('usage stats loading', () => {
    it('renders the key list without waiting for slow usage stats', async () => {
      let resolveUsage!: (value: { stats: Record<string, unknown> }) => void
      getDashboardApiKeysUsage.mockReturnValue(new Promise((resolve) => { resolveUsage = resolve }))
      const wrapper = await mountView()

      const table = wrapper.findComponent({ name: 'DataTable' })
      expect(table.props('loading')).toBe(false)
      expect(table.props('data')).toHaveLength(1)
      expect(wrapper.find('[data-test="usage-pending"]').exists()).toBe(true)

      resolveUsage({
        stats: { 1: { api_key_id: 1, today_actual_cost: 0.5, total_actual_cost: 12.25 } },
      })
      await flushPromises()
      expect(wrapper.find('[data-test="usage-pending"]').exists()).toBe(false)
      expect(wrapper.get('[data-test="usage"]').text()).toContain('$12.2500')
    })

    it('stops showing usage placeholders when the usage request fails', async () => {
      const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
      getDashboardApiKeysUsage.mockRejectedValue(new Error('timeout'))
      const wrapper = await mountView()

      expect(wrapper.find('[data-test="usage-pending"]').exists()).toBe(false)
      const usage = () => wrapper.get('[data-test="usage"]').text()
      expect(usage()).not.toContain('$')
      expect(usage()).toContain('—')

      getDashboardApiKeysUsage.mockResolvedValueOnce({
        stats: { 1: { api_key_id: 1, today_actual_cost: 0, total_actual_cost: 12 } },
      })
      await wrapper.get('button[title="Refresh"]').trigger('click')
      await flushPromises()
      expect(usage()).toContain('$0.0000')
      expect(usage()).toContain('$12.0000')

      await wrapper.get('button[title="Refresh"]').trigger('click')
      await flushPromises()
      expect(usage()).not.toContain('$')
      consoleError.mockRestore()
    })
  })
})
