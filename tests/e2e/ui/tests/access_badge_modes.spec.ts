import { test, expect } from './utils/fixtures';
import { getMagicLinkToken, clearMailpit } from './utils/mailpit';
import { V2 } from './utils/portal';

/**
 * The access badge in the reservations table names the reservation's actual mode (#2696).
 *
 * It used to say "IP Whitelist" for every protected mode except passcode-only, so an OR or AND
 * tunnel -- the most protected ones -- was labelled whitelist-only. Each row is asserted with its
 * exact text (toHaveText is a full match), so a badge that still reads "IP Whitelist" for AND
 * fails rather than matching a substring.
 */
const adminEmail = 'admin@lfr-demo.local'; // From tests/e2e/server-config.yaml

const row = (id: number, subdomain: string, access_mode: string) => ({
  id,
  user_id: 'u1',
  user_email: adminEmail,
  subdomain,
  domain: 'lfr-demo.local',
  access_mode,
  passcode: access_mode === 'whitelist' ? '' : '********',
  whitelist_ips: access_mode === 'passcode' ? '' : '203.0.113.0/24',
  extension_requested: false,
  expires_at: '2027-12-25T09:30:00Z',
  created_at: '2026-08-11T15:39:37Z',
});
const RESERVATIONS = [
  row(1, 'mode-passcode', 'passcode'),
  row(2, 'mode-whitelist', 'whitelist'),
  row(3, 'mode-or', 'or'),
  row(4, 'mode-and', 'and'),
];

async function loginV2(page: any) {
  await clearMailpit();
  await page.goto(`${V2}/`);
  await page.fill('#email-input', adminEmail);
  await page.click('button[type="submit"]');
  const token = await getMagicLinkToken(adminEmail);
  expect(token).toBeTruthy();
  await page.goto(`${V2}/login?token=${token}`);
  await page.waitForURL(`**${V2}/dashboard`);
}

test.describe('V2 reservations table: access badge per mode (#2696)', () => {
  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  });

  test('each protected mode gets its own badge', async ({ page }) => {
    await loginV2(page);
    await page.route('**/api/portal/reservations', async (route: any) => {
      if (route.request().method() !== 'GET') return route.fallback();
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          reservations: RESERVATIONS,
          limit: 10,
          used: RESERVATIONS.length,
          custom_domain_limit: 1,
          custom_domain_used: 0,
        }),
      });
    });
    await page.goto(`${V2}/dashboard`);

    const badge = (subdomain: string) =>
      page
        .locator('tr', { hasText: subdomain })
        .first()
        .locator('span.badge.badge-warning');

    await expect(badge('mode-passcode')).toHaveText('🔑 Passcode');
    await expect(badge('mode-whitelist')).toHaveText('🛡 IP Whitelist');
    await expect(badge('mode-or')).toHaveText('🔑/🛡 Passcode OR Whitelist');
    await expect(badge('mode-and')).toHaveText('🔒 Passcode AND Whitelist');
  });
});
