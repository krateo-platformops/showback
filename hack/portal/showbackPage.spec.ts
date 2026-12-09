/**
 * The Cost showback page, drawn by the frontend's own build, from the widgets this chart renders.
 *
 * Copy this file to ui/e2e/ of a krateo-platformops/frontend checkout and run it with the chart's fixtures
 * (hack/portal/render-fixtures.py): the harness mocks snowplow with `page.route`, as the other specs there do.
 *   SHOWBACK_FIXTURES=<fixtures.json> SHOWBACK_SHOTS=<dir> npx playwright test -c e2e/playwright.config.ts showbackPage
 * Light and dark, 1280 wide, one screenshot per page state.
 */
import { expect, test, type Page } from '@playwright/test'
import { readFileSync } from 'node:fs'

const PORT = process.env.E2E_PORT ?? '4174'
const api = 'widgets.templates.krateo.io/v1beta1'
const INIT = `/call?resource=layouts&apiVersion=${api}&name=app-shell&namespace=krateo-system`
const NAV = `/call?resource=menus&apiVersion=${api}&name=sidebar-nav&namespace=krateo-system`
const ref = (id: string, resource: string, name: string) => ({ allowed: true, id, path: `/call?resource=${resource}&apiVersion=${api}&name=${name}&namespace=krateo-system`, payload: {}, verb: 'GET' })
const widget = (kind: string, name: string, widgetData: Record<string, unknown>, refs: unknown[] = []) => ({
  apiVersion: api, kind, metadata: { name, namespace: 'krateo-system', uid: `uid-${name}` }, spec: { widgetData }, status: { resourcesRefs: { items: refs }, widgetData },
})
const scenarios = JSON.parse(readFileSync(process.env.SHOWBACK_FIXTURES ?? 'showback-fixtures.json', 'utf8')) as Record<string, Record<string, unknown>>

const shell: Record<string, unknown> = {
  'app-shell': widget('Layout', 'app-shell', { hasSider: true, sider: { resourceRefId: 'sider' } }, [ref('sider', 'flexes', 'sider-content')]),
  'sider-content': widget('Flex', 'sider-content', { allowedResources: ['menus'], items: [{ resourceRefId: 'nav' }], vertical: true }, [ref('nav', 'menus', 'sidebar-nav')]),
  'sidebar-nav': widget('Menu', 'sidebar-nav', { items: [{ label: 'Cost showback', order: 35, path: '/showback', resourceRefId: 'page' }] }, [ref('page', 'flexes', 'page-showback')]),
}

const open = async (page: Page, widgets: Record<string, unknown>) => {
  const snowplow = `http://localhost:${PORT}/sp`
  await page.addInitScript(() => { window.localStorage.setItem('K_user', JSON.stringify({ accessToken: 'SYNTHETIC-TOKEN-never-leaves', user: { displayName: 'Ada', username: 'ada' } })) })
  await page.route('**/config/config.json', (route) => route.fulfill({
    body: JSON.stringify({
      api: { AUTHN_API_BASE_URL: `${snowplow}/authn`, EVENTS_API_BASE_URL: `${snowplow}/events`, EVENTS_PUSH_API_BASE_URL: `${snowplow}/events`, INIT, NAV, SNOWPLOW_API_BASE_URL: snowplow },
      params: { DELAY_SAVE_NOTIFICATION: '10000', FRONTEND_NAMESPACE: 'krateo-system', PUBLIC_NAMESPACE: 'krateo-public' },
    }),
    contentType: 'application/json',
  }))
  await page.route('**/sp/**', (route) => {
    const body = { ...shell, ...widgets }[new URL(route.request().url()).searchParams.get('name') ?? '']
    return route.fulfill({ body: JSON.stringify(body ?? { message: 'not found' }), contentType: 'application/json', status: body ? 200 : 404 })
  })
  await page.goto('/showback')
}

const expected: Record<string, RegExp> = {
  'platform-usage': /Usage and cost/, 'platform-empty': /No usage recorded yet/, 'platform-no-price': /No price list is loaded yet/, 'tenant-usage': /Usage and cost/,
}

for (const scheme of ['light', 'dark'] as const) {
  for (const name of Object.keys(scenarios)) {
    test.describe(`${scheme} ${name}`, () => {
      test.use({ colorScheme: scheme, viewport: { height: 900, width: 1280 } })
      test('renders', async ({ page }) => {
        await open(page, scenarios[name])
        await expect(page.getByText(expected[name]).first()).toBeVisible()
        await expect(page.getByText('Cost showback').first()).toBeVisible()
        await page.waitForTimeout(2000)
        if (process.env.SHOWBACK_SHOTS) { await page.screenshot({ fullPage: true, path: `${process.env.SHOWBACK_SHOTS}/${name}-${scheme}.png` }) }
      })
    })
  }
}
