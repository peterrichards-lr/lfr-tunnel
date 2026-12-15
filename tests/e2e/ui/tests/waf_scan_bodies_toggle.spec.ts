import { test, expect } from './utils/fixtures';
import { getMagicLinkToken, clearMailpit } from './utils/mailpit';
import { V2 } from './utils/portal';

/**
 * The per-tunnel opt-in to the WAF's request-body rules (#2691).
 *
 * Off by default since #2688, because the rules refuse ordinary content. This checkbox is the only
 * way to switch them on for a tunnel, so the spec asserts the two things a source check cannot:
 * the dialog shows the STORED value (not always unchecked), and the value the user leaves it at is
 * what the save actually sends. The second is asserted on the request body itself -- a checkbox
 * that renders and toggles but never reaches the POST would pass every visual assertion.
 */
const adminEmail = 'admin@lfr-demo.local'; // From tests/e2e/server-config.yaml

const reservation = (subdomain: string, scan: boolean) => ({
  id: subdomain === 'scanning' ? 1 : 2,
  user_id: 'u1',
  user_email: adminEmail,
  subdomain,
  domain: 'lfr-demo.local',
  access_mode: 'public',
  passcode: '',
  whitelist_ips: '',
  scan_request_bodies: scan,
  expires_at: '2027-12-25T09:30:00Z',
  created_at: '2026-08-11T15:39:37Z',
});
const RESERVATIONS = [
  reservation('scanning', true),
  reservation('plain', false),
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

async function stubReservations(page: any) {
  await page.route('**/api/portal/reservations', async (route: any) => {
    if (route.request().method() !== 'GET') return route.fallback();
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        reservations: RESERVATIONS,
        limit: 5,
        used: RESERVATIONS.length,
        custom_domain_limit: 1,
        custom_domain_used: 0,
      }),
    });
  });
}

// Captures the access-control save instead of letting it reach the gateway, whose database does
// not hold these stubbed reservations.
async function captureSave(page: any): Promise<() => any> {
  let body: any = null;
  await page.route(
    '**/api/portal/reservations/access-control',
    async (route: any) => {
      body = route.request().postDataJSON();
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ status: 'success' }),
      });
    },
  );
  return () => body;
}

async function openAccessControl(page: any, subdomain: string) {
  await page.goto(`${V2}/dashboard`);
  const row = page.locator('tr', { hasText: subdomain }).first();
  await row.getByRole('button', { name: /Access Control/ }).click();
  await expect(page.getByRole('dialog')).toBeVisible();
}

// The dialog's one primary button is Save. Clicked by role in the dialog rather than by its label,
// which is a prefix of other buttons the portal ships ("Save Changes", "Save Limit", ...).
const save = (page: any) =>
  page.getByRole('dialog').locator('button.btn-primary').click();

const toggle = (page: any) =>
  page.getByRole('checkbox', { name: /Scan request bodies/ });

test.describe('V2 per-tunnel WAF body-scan opt-in (#2691)', () => {
  test.afterEach(async ({ page }) => {
    await page.unrouteAll({ behavior: 'ignoreErrors' });
  });

  test('shows the stored opt-in, and saving sends what the box says', async ({
    page,
  }) => {
    await loginV2(page);
    await stubReservations(page);
    const saved = await captureSave(page);

    await openAccessControl(page, 'scanning');
    await expect(toggle(page)).toBeChecked();

    await toggle(page).uncheck();
    await save(page);
    await expect.poll(saved).not.toBeNull();
    expect(saved().subdomain).toBe('scanning');
    expect(saved().scan_request_bodies).toBe(false);
  });

  test('a tunnel that never opted in opens unchecked and can opt in', async ({
    page,
  }) => {
    await loginV2(page);
    await stubReservations(page);
    const saved = await captureSave(page);

    await openAccessControl(page, 'plain');
    await expect(toggle(page)).not.toBeChecked();

    await toggle(page).check();
    await save(page);
    await expect.poll(saved).not.toBeNull();
    expect(saved().subdomain).toBe('plain');
    expect(saved().scan_request_bodies).toBe(true);
  });
});
