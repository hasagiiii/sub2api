import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { describe, expect, it, vi } from 'vitest'
import type { CustomMenuItem } from '@/types'
import AppSidebar from '../AppSidebar.vue'

const stores = vi.hoisted(() => ({
  app: { cachedPublicSettings: { custom_menu_items: [] as CustomMenuItem[], custom_menu_embed_auth_params: false } },
  auth: { isAdmin: false, isSimpleMode: false, user: { id: 1 } },
  admin: { customMenuItems: [], fetch: vi.fn() },
}))
vi.mock('@/stores', () => ({
  useAppStore: () => stores.app,
  useAuthStore: () => stores.auth,
  useAdminSettingsStore: () => stores.admin,
  useOnboardingStore: () => ({ isCurrentStep: () => false }),
  usePaymentStore: () => ({ resetRechargePromo: vi.fn() }),
  useInboxStore: () => ({ messages: [], localAckSeq: 0 }),
}))
vi.mock('vue-router', () => ({
  useRoute: () => ({ path: '/dashboard' }),
  useRouter: () => ({ push: vi.fn() }),
}))
vi.mock('@/utils/featureFlags', () => ({
  FeatureFlags: {},
  makeSidebarFlag: () => () => false,
  resolveFeatureFlag: () => false,
}))
vi.mock('@/composables/useAdminFileManager', () => ({
  makeFileManagerSidebarFlag: () => () => false,
  ensureAdminFileManagerStatus: vi.fn(),
}))
vi.mock('@/composables/useBatchImageAccess', () => ({
  useBatchImageAccess: () => ({ canUseBatchImage: { value: false }, refreshBatchImageAccess: vi.fn() }),
}))
vi.mock('@/composables/useAffiliateRechargeDot', () => ({
  useAffiliateRechargeDot: () => ({ hasUnread: { value: false } }),
}))

const i18n = createI18n({ legacy: false, locale: 'en', messages: { en: {} }, missingWarn: false, fallbackWarn: false })

describe.each([false, true])('user custom menus (admin=%s)', (isAdmin) => {
  it.each([
    ['new_tab', 'https://example.com/docs', 'https://example.com/docs', '_blank'],
    ['same_tab', 'https://example.com/docs', 'https://example.com/docs', '_self'],
    ['iframe', 'https://example.com/docs', '/custom/docs', undefined],
    ['new_tab', 'md:guide', '/custom/docs', '_blank'],
  ] as const)('honors %s for %s', (action, url, href, target) => {
    stores.auth.isAdmin = isAdmin
    stores.app.cachedPublicSettings.custom_menu_items = [{
      id: 'docs', label: 'Custom docs', icon_svg: '', visibility: 'user', sort_order: 0, action, url,
    }]
    const wrapper = mount(AppSidebar, {
      global: {
        plugins: [i18n],
        stubs: {
          VersionBadge: true, HelpTooltip: true, Icon: true,
          RouterLink: { props: ['to'], template: '<a :href="to" data-router-link><slot /></a>' },
        },
      },
    })
    try {
      if (isAdmin) {
        expect(wrapper.find('a[href="/admin/harvest-flow"]').exists()).toBe(false)
        expect(wrapper.find('a[href="/admin/proxies"]').exists()).toBe(true)
        expect(wrapper.find('a[href="/admin/settings"]').exists()).toBe(true)
      }
      const link = wrapper.findAll('a').find((node) => node.text() === 'Custom docs')!
      expect(link).toBeDefined()
      expect(link.attributes('href')).toBe(href)
      expect(link.attributes('target')).toBe(target)
      expect(link.attributes('rel')).toBe(target === '_blank' ? 'noopener noreferrer' : undefined)
      expect(link.attributes('data-router-link') !== undefined).toBe(action === 'iframe')
    } finally {
      wrapper.unmount()
    }
  })
})
