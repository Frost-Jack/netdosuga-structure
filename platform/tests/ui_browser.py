"""Browser regressions for the real UI, with a local HTTP fixture instead of Docker.

Install Playwright, then run ``python platform/tests/ui_browser.py``. A locally
installed Edge or Chrome is used when available; otherwise install Chromium with
``python -m playwright install chromium``. Use --browser PATH for another binary
and --screenshots DIRECTORY to capture the reviewed screens. These fixtures are
only browser contracts: they do not verify the real services or payment gateway.
"""

from copy import deepcopy
from functools import partial
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import argparse
import os
import threading
import unittest
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import expect, sync_playwright


ROOT = Path(__file__).resolve().parents[2]
WEB = ROOT / "gateway" / "web"
TRACE = "1234567890abcdef1234567890abcdef"
BANK_URL = "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=a67b0ced-c9a4-4cfb-bce3-b9595afaafc1"
MALICIOUS_TITLE = '<img src="/inert-probe" data-probe="literal">'
LONG_TITLE = "Сверхдлинноеназваниесобытиябезпробелов" * 3


def fixture_offers():
    result = []
    for index, (title, category, price) in enumerate((
        ("Джаз под открытым небом", "Музыка", 180000),
        ("Искусство видеть", "Выставки", 70000),
        ("Спектакль «После полуночи»", "Театр", 240000),
        ("Город на бегу", "Спорт", 0),
        (LONG_TITLE, "Культура", 50000),
        (MALICIOUS_TITLE, "Культура", 10000),
    )):
        result.append({
            "id": f"offer-{index}", "title": title, "city": "Москва",
            "category": category, "description": "Вечер, который останется с вами. Приходите за новыми впечатлениями.",
            "price_cents": price, "available": 24 if index != 3 else 0,
            "capacity": 30, "status": "PUBLISHED", "vendor_id": "fixture-vendor",
        })
    return result


def fixture_order(provider="mock", status="RESERVED", payment_status="NOT_STARTED"):
    offer = fixture_offers()[0]
    return {
        "id": "fixture-order", "created_at": "2026-12-17T16:00:00Z",
        "expires_at": "2030-12-17T16:15:00Z", "status": status,
        "total_cents": 180000, "commission_cents": 18000,
        "items": [{"offer_id": offer["id"], "title": offer["title"], "quantity": 1, "total_cents": 180000}],
        "tickets": ([{"code": "private-fixture-ticket", "status": "VALID", "offer_id": offer["id"]}] if status == "PAID" else []),
        "payment": {"provider": provider, "environment": "test" if provider == "sber" else "local",
                    "status": payment_status, "final": payment_status == "SUCCEEDED", "attempt_number": 1},
    }


class Fixture:
    """Explicit API responses using the production paths and request bodies."""

    def __init__(self, role=None, mode="mock"):
        self.role = role
        self.mode = mode
        self.offers = fixture_offers()
        self.items = []
        self.orders = []
        self.applications = [{"id": "application-1", "title": "Новый городской фестиваль",
                              "organization": "Студия города", "city": "Москва", "category": "Музыка", "status": "PENDING"}]
        self.fail_catalog = False
        self.fail_login = False
        self.fail_cart = False
        self.requests = []
        self.unexpected = []

    @property
    def user(self):
        return {"id": "fixture-" + self.role, "name": "Александр", "role": self.role} if self.role else None

    def cart(self):
        return {"items": deepcopy(self.items), "total_cents": sum(item["total_cents"] for item in self.items)}

    def handle(self, route):
        request = route.request
        parsed = urlsplit(request.url)
        path, method = parsed.path, request.method
        body = request.post_data_json if request.post_data else {}
        self.requests.append({"path": path, "method": method, "body": body, "key": request.headers.get("idempotency-key")})

        def respond(data=None, status=200):
            route.fulfill(status=status, json={**(data or {}), "demo": True, "trace_id": TRACE},
                          headers={"X-Gateway-Instance": "fixture-gateway", "X-Order-Instance": "fixture-order"})

        if path == "/api/v1/auth/session":
            respond({"user": self.user}, 200 if self.user else 401)
        elif path in ("/api/v1/auth/login", "/api/v1/auth/register"):
            if self.fail_login:
                respond({"code": "INVALID_CREDENTIALS"}, 401)
            else:
                self.role = body.get("role") or "customer"
                respond({"user": self.user}, 201 if path.endswith("register") else 200)
        elif path == "/api/v1/auth/logout":
            self.role = None
            route.fulfill(status=204)
        elif path == "/api/v1/shop/catalog":
            if self.fail_catalog:
                respond({"code": "UNAVAILABLE"}, 503)
            else:
                query = parse_qs(parsed.query)
                offers = [offer for offer in self.offers
                          if (not query.get("city") or offer["city"] == query["city"][0])
                          and (not query.get("category") or offer["category"] == query["category"][0])]
                respond({"offers": deepcopy(offers)})
        elif path == "/api/v1/shop/cart":
            respond({"cart": self.cart(), "payment_mode": self.mode})
        elif path == "/api/v1/shop/cart/items":
            if self.fail_cart:
                respond({"code": "UNAVAILABLE"}, 503)
                return
            offer = next(offer for offer in self.offers if offer["id"] == body["offer_id"])
            self.items = [item for item in self.items if item["offer_id"] != offer["id"]]
            self.items.append({**deepcopy(offer), "offer_id": offer["id"], "quantity": body["quantity"],
                               "total_cents": offer["price_cents"] * body["quantity"]})
            respond({"cart": self.cart()})
        elif path.startswith("/api/v1/shop/cart/items/") and method == "DELETE":
            self.items = [item for item in self.items if item["offer_id"] != path.rsplit("/", 1)[1]]
            respond({"cart": self.cart()})
        elif path == "/api/v1/shop/orders" and method == "GET":
            respond({"orders": deepcopy(self.orders), "payment_mode": self.mode})
        elif path == "/api/v1/shop/orders" and method == "POST":
            order = fixture_order("sber" if self.mode == "sber-test" else "mock")
            order["items"] = deepcopy(self.items)
            order["total_cents"] = self.cart()["total_cents"]
            self.orders = [order]
            self.items = []
            respond({"order": deepcopy(order)})
        elif path == "/api/v1/shop/orders/fixture-order/pay":
            order = self.orders[0]
            if body.get("scenario") == "error":
                respond({"code": "MOCK_DECLINED"}, 502)
            elif order["payment"]["provider"] == "sber":
                order["payment"].update(status="PENDING", final=False, form_url=BANK_URL)
                respond({"order": deepcopy(order)})
            else:
                order["status"] = "PAID"
                order["payment"].update(status="SUCCEEDED", final=True)
                order["tickets"] = [{"code": "private-fixture-ticket", "status": "VALID", "offer_id": "offer-0"}]
                respond({"order": deepcopy(order)})
        elif path == "/api/v1/shop/orders/fixture-order/cancel":
            order = self.orders[0]
            order["status"] = "CANCELLED"
            for ticket in order["tickets"]:
                ticket["status"] = "REVOKED"
            respond({"order": deepcopy(order)})
        elif path == "/api/v1/shop/orders/fixture-order":
            respond({"order": deepcopy(self.orders[0])})
        elif path == "/api/v1/shop/applications" and method == "GET":
            respond({"applications": deepcopy(self.applications)})
        elif path == "/api/v1/shop/applications" and method == "POST":
            self.applications.append({**body, "id": "application-2", "status": "PENDING"})
            respond({"application": self.applications[-1]})
        elif path == "/api/v1/shop/applications/application-1/approve":
            self.applications[0]["status"] = "APPROVED"
            respond({"application": self.applications[0]})
        elif path == "/api/v1/shop/applications/application-1/reject":
            self.applications[0]["status"] = "REJECTED"
            respond({"application": self.applications[0]})
        elif path == "/api/v1/shop/offers/offer-0" and method == "PATCH":
            self.offers[0].update(body)
            respond({"offer": deepcopy(self.offers[0])})
        elif path == "/api/v1/shop/offers":
            respond({"offers": [deepcopy(self.offers[0])]})
        elif path == "/api/v1/shop/sales":
            respond({"sales": [{"title": self.offers[0]["title"], "total_cents": 180000, "commission_cents": 18000,
                                "quantity": 1, "created_at": "2026-12-17T16:00:00Z"}],
                     "gross_cents": 180000, "commission_cents": 18000, "net_cents": 162000})
        else:
            self.unexpected.append(f"{method} {path}")
            respond({"code": "UNKNOWN_FIXTURE_ENDPOINT"}, 501)


class QuietHandler(SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass


class UIBrowserTests(unittest.TestCase):
    executable = None
    screenshot_dir = None

    @classmethod
    def setUpClass(cls):
        cls.server = ThreadingHTTPServer(("127.0.0.1", 0), partial(QuietHandler, directory=str(WEB)))
        cls.thread = threading.Thread(target=cls.server.serve_forever, daemon=True)
        cls.thread.start()
        cls.base = f"http://127.0.0.1:{cls.server.server_port}"
        cls.playwright = sync_playwright().start()
        cls.browser = cls.playwright.chromium.launch(executable_path=cls.executable)
        print(f"Browser: {cls.browser.version}; real assets: {WEB}", flush=True)

    @classmethod
    def tearDownClass(cls):
        cls.browser.close()
        cls.playwright.stop()
        cls.server.shutdown()
        cls.server.server_close()
        cls.thread.join(timeout=2)

    def setUp(self):
        self.context = self.browser.new_context(viewport={"width": 1440, "height": 1080}, reduced_motion="reduce")
        self.page = self.context.new_page()
        self.page.set_default_timeout(5000)
        self.errors = []
        self.page.on("pageerror", lambda error: self.errors.append(str(error)))
        self.fixture = Fixture()
        self.page.route("**/api/v1/**", lambda route: self.fixture.handle(route))

    def tearDown(self):
        try:
            self.assertEqual(self.errors, [], "Uncaught browser JavaScript errors")
            self.assertEqual(self.fixture.unexpected, [], "Unexpected API contract")
        finally:
            self.context.close()

    def open(self, role=None, mode="mock", suffix="/"):
        self.fixture.role, self.fixture.mode = role, mode
        self.page.goto(self.base + suffix)
        expect(self.page.locator("#content")).not_to_contain_text("Загружаем…")
        expect(self.page.locator("#refresh")).to_be_enabled()

    def view(self, name):
        self.page.locator(f'nav [data-view="{name}"]').click()
        expect(self.page.locator("#content")).to_have_class(name)
        expect(self.page.locator("#refresh")).to_be_enabled()

    def card(self, title):
        return self.page.locator("#content article").filter(has=self.page.get_by_role("heading", name=title, exact=True))

    def screenshot(self, name, full_page=True):
        if self.screenshot_dir:
            self.screenshot_dir.mkdir(parents=True, exist_ok=True)
            self.page.screenshot(path=str(self.screenshot_dir / f"{name}.png"), full_page=full_page, animations="disabled")

    def test_public_catalog_escaping_and_filter(self):
        self.open()
        expect(self.card(MALICIOUS_TITLE)).to_be_visible()
        expect(self.page.locator("[data-probe=literal]")).to_have_count(0)
        expect(self.card("Город на бегу").get_by_role("button", name="Войти и купить")).to_have_count(0)
        self.page.locator("#city").fill("Неизвестный город")
        self.page.locator("#filter").click()
        expect(self.page.locator("#content article")).to_have_count(0)
        expect(self.page.locator("#content")).not_to_be_empty()

    def test_mobile_has_no_horizontal_overflow(self):
        self.fixture.role = "customer"
        for width in (360, 390, 768):
            with self.subTest(width=width):
                self.page.set_viewport_size({"width": width, "height": 900})
                self.open("customer")
                expect(self.card(LONG_TITLE)).to_be_visible()
                self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))

    def test_event_details_and_organizer_metadata(self):
        self.fixture.offers[0].update(venue="Малый зал", address="Лесная, 10", starts_at="2027-05-01T16:00:00Z")
        self.open("customer")
        self.card("Джаз под открытым небом").get_by_role("button", name="О событии").click()
        expect(self.page.locator("#event-details")).to_be_visible()
        expect(self.page.locator("#event-detail-content")).to_contain_text("Малый зал")
        expect(self.page.locator("#event-detail-content")).to_contain_text("Лесная, 10")
        self.page.keyboard.press("Escape")
        self.open("vendor")
        self.view("offers")
        self.page.locator('[name="venue"]').fill("Большой зал")
        self.page.get_by_role("button", name="Сохранить", exact=True).click()
        expect(self.page.locator('[name="venue"]')).to_have_value("Большой зал")
        self.assertEqual(self.fixture.offers[0]["venue"], "Большой зал")

    def test_cart_event_details_keep_cart_and_restore_focus(self):
        offer = self.fixture.offers[0]
        offer.update(venue="Малый зал", address="Лесная, 10", starts_at="2027-05-01T16:00:00Z")
        self.fixture.items = [{"offer_id": offer["id"], "title": offer["title"], "quantity": 2,
                               "price_cents": offer["price_cents"], "total_cents": offer["price_cents"] * 2}]
        before = deepcopy(self.fixture.items)
        for width in (1440, 390, 320):
            with self.subTest(width=width):
                self.page.set_viewport_size({"width": width, "height": 900})
                self.open("customer")
                self.view("cart")
                detail = self.page.get_by_role("button", name="О событии", exact=True)
                detail.click()
                expect(self.page.locator("#event-details")).to_be_visible()
                expect(self.page.locator("#content")).to_have_class("cart")
                content = self.page.locator("#event-detail-content")
                for text in (offer["title"], offer["description"], "Малый зал", "Лесная, 10"):
                    expect(content).to_contain_text(text)
                expect(content.get_by_role("button", name="Выбрать билеты")).to_have_count(0)
                self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                if width == 390:
                    self.screenshot("ui-cart-event-details-mobile")
                self.page.get_by_role("button", name="Вернуться в корзину").click()
                expect(self.page.locator("#event-details")).to_be_hidden()
                expect(detail).to_be_focused()
                detail.click()
                expect(self.page.locator("#event-details")).to_be_visible()
                self.page.keyboard.press("Escape")
                expect(self.page.locator("#event-details")).to_be_hidden()
                expect(detail).to_be_focused()
                self.assertEqual(self.fixture.items, before)
        self.fixture.offers = []
        detail.click()
        expect(self.page.locator("#event-detail-content")).to_contain_text("Подробное описание сейчас недоступно")
        self.page.keyboard.press("Escape")
        self.fixture.fail_catalog = True
        detail.click()
        expect(self.page.locator("#result")).to_have_class("error")
        expect(detail).to_be_enabled()
        expect(self.page.locator("#content")).to_have_class("cart")
        self.assertEqual(self.fixture.items, before)

    def test_purchased_ticket_event_details_preserve_order_and_private_code(self):
        offer = self.fixture.offers[0]
        offer.update(venue="Малый зал", address="Лесная, 10", starts_at="2027-05-01T16:00:00Z")
        order = fixture_order("mock", "PAID", "SUCCEEDED")
        self.fixture.orders = [order]
        before = deepcopy(order)
        self.open("customer")
        self.view("orders")
        self.page.get_by_role("button", name="Подробнее", exact=True).click()
        detail = self.page.locator(".ticket-grid").get_by_role("button", name="О событии", exact=True)
        for width in (1440, 390, 320):
            with self.subTest(width=width):
                self.page.set_viewport_size({"width": width, "height": 900})
                detail.click()
                expect(self.page.locator("#event-details")).to_be_visible()
                expect(self.page.locator("#content")).to_have_class("orders")
                content = self.page.locator("#event-detail-content")
                for text in (offer["title"], offer["description"], "Малый зал", "Лесная, 10", "1 мая"):
                    expect(content).to_contain_text(text)
                expect(content).not_to_contain_text("private-fixture-ticket")
                expect(content.get_by_role("button", name="Выбрать билеты")).to_have_count(0)
                self.page.get_by_role("button", name="Вернуться к билетам").click()
                expect(self.page.locator("#event-details")).to_be_hidden()
                expect(detail).to_be_focused()
                expect(self.page.locator(".ticket code")).to_have_text("private-fixture-ticket")
                self.assertEqual(order, before)
        order["refund"] = {"status": "UNKNOWN"}
        self.page.locator("#refresh").click()
        self.page.get_by_role("button", name="Подробнее", exact=True).click()
        detail.click()
        expect(self.page.locator("#event-details")).to_be_visible()
        expect(self.page.locator(".ticket code")).to_have_count(0)
        self.page.keyboard.press("Escape")
        expect(detail).to_be_focused()

    def test_event_gallery_arrows_keyboard_and_failed_photo(self):
        self.page.route("https://images.unsplash.com/**", lambda route: route.fulfill(
            content_type="image/svg+xml", body='<svg xmlns="http://www.w3.org/2000/svg" width="600" height="300"><rect width="600" height="300" fill="#334a3d"/></svg>'))
        offer = self.fixture.offers[0]
        offer.update(id="offer-demo-3", image_url="https://images.unsplash.com/fixture-cover")
        for width in (1440, 390, 320):
            with self.subTest(width=width):
                self.page.set_viewport_size({"width": width, "height": 900})
                self.open("customer")
                self.card(offer["title"]).get_by_role("button", name="О событии", exact=True).click()
                expect(self.page.locator(".gallery-slide")).to_have_count(3)
                expect(self.page.locator(".gallery-counter")).to_have_text("1 / 3")
                self.page.get_by_role("button", name="Следующее фото", exact=True).click()
                expect(self.page.locator(".gallery-counter")).to_have_text("2 / 3")
                self.page.get_by_role("button", name="Предыдущее фото", exact=True).click()
                expect(self.page.locator(".gallery-counter")).to_have_text("1 / 3")
                self.page.get_by_role("button", name="Предыдущее фото", exact=True).click()
                expect(self.page.locator(".gallery-counter")).to_have_text("3 / 3")
                self.page.locator(".gallery-track").press("ArrowRight")
                expect(self.page.locator(".gallery-counter")).to_have_text("1 / 3")
                self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                self.page.keyboard.press("Escape")
                expect(self.page.locator("#event-details")).to_be_hidden()
        self.page.route("https://images.unsplash.com/**", lambda route: route.abort())
        self.open("customer")
        self.card(offer["title"]).get_by_role("button", name="О событии", exact=True).click()
        self.page.get_by_role("button", name="Следующее фото", exact=True).click()
        expect(self.page.locator(".gallery-counter")).to_have_text("2 / 3")
        expect(self.page.locator(".gallery-slide").nth(1).locator(".event-art")).to_be_visible()
        self.page.get_by_role("button", name="Следующее фото", exact=True).click()
        expect(self.page.locator(".gallery-counter")).to_have_text("3 / 3")

    def test_cart_quantity_and_cancel_confirmation(self):
        self.open("customer")
        self.card("Джаз под открытым небом").get_by_role("button", name="В корзину", exact=True).click()
        self.view("cart")
        self.page.get_by_label("Количество билетов", exact=True).fill("3")
        self.page.get_by_role("button", name="Обновить количество").click()
        expect(self.page.get_by_label("Количество билетов", exact=True)).to_have_value("3")
        self.assertEqual(self.fixture.items[0]["quantity"], 3)
        self.fixture.orders = [fixture_order("mock", "PAID", "SUCCEEDED")]
        self.view("orders")
        self.page.get_by_role("button", name="Отменить / вернуть").click()
        expect(self.page.locator("#confirm-action")).to_be_visible()
        self.page.keyboard.press("Escape")
        expect(self.page.locator("#confirm-action")).to_be_hidden()
        self.assertFalse(any(r["path"].endswith("/cancel") for r in self.fixture.requests))
        self.page.get_by_role("button", name="Отменить / вернуть").click()
        self.page.get_by_role("button", name="Подтвердить возврат").click()
        expect(self.page.locator("#content")).to_contain_text("Отменён")

    def test_cabinet_long_content_and_compact_mobile_hero(self):
        paid = fixture_order("mock", "PAID", "SUCCEEDED")
        cancelled = fixture_order("mock", "CANCELLED", "REFUNDED")
        cancelled["id"] = "cancelled-example"
        cancelled["refund"] = {"status": "REFUNDED"}
        paid["items"], paid["tickets"] = [], []
        cancelled["items"] = []
        self.fixture.orders = [paid, cancelled]
        self.open("customer")
        self.view("orders")
        self.screenshot("ui-orders-overview")
        self.fixture.offers[0].update(title=LONG_TITLE, venue=LONG_TITLE, address=LONG_TITLE)
        self.fixture.applications[0]["title"] = LONG_TITLE
        paid["items"] = [{"title": LONG_TITLE, "quantity": 20, "total_cents": 1999999980}]
        paid["total_cents"] = 1999999980
        for width in (320, 390, 768, 1440):
            self.page.set_viewport_size({"width": width, "height": 900})
            for role, section in (("customer", "orders"), ("vendor", "offers"), ("admin", "applications")):
                with self.subTest(width=width, role=role):
                    self.open(role)
                    self.view(section)
                    self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                    expect(self.page.locator("#content")).to_contain_text(LONG_TITLE)
        self.page.set_viewport_size({"width": 390, "height": 844})
        self.fixture.offers = fixture_offers()[:3]
        self.open()
        self.assertLess(self.page.locator("#hero").bounding_box()["height"], 210)
        self.screenshot("ui-mobile-compact")

    def test_six_inactive_tickets_are_compact_and_private(self):
        order = fixture_order("mock", "CANCELLED", "REFUNDED")
        order["refund"] = {"status": "REFUNDED"}
        order["tickets"] = [{"code": "private-revoked-" + str(i), "status": "REVOKED", "offer_id": "offer-0"} for i in range(6)]
        order["items"][0]["quantity"] = 6
        self.fixture.orders = [order]
        for width in (1440, 768, 390, 320):
            with self.subTest(width=width):
                self.page.set_viewport_size({"width": width, "height": 1000})
                self.open("customer")
                self.view("orders")
                self.page.get_by_role("button", name="Подробнее", exact=True).click()
                expect(self.page.locator(".ticket-grid > .ticket")).to_have_count(6)
                expect(self.page.locator(".ticket code")).to_have_count(0)
                self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                if width == 1440:
                    self.assertLess(self.page.locator(".ticket-grid").bounding_box()["height"], 500)
                    self.screenshot("ui-tickets-grid-desktop")
                if width == 390:
                    self.screenshot("ui-tickets-grid-mobile")
                reads = sum(r["path"] == "/api/v1/shop/orders/fixture-order" for r in self.fixture.requests)
                collapse = self.page.get_by_role("button", name="Свернуть", exact=True)
                expect(collapse).to_have_attribute("aria-expanded", "true")
                collapse.click()
                expect(self.page.locator(".order-details")).to_have_count(0)
                expand = self.page.get_by_role("button", name="Подробнее", exact=True)
                expect(expand).to_have_attribute("aria-expanded", "false")
                expect(expand).to_be_focused()
                expect(expand).to_be_in_viewport()
                self.assertEqual(sum(r["path"] == "/api/v1/shop/orders/fixture-order" for r in self.fixture.requests), reads)
                expand.press("Enter")
                expect(self.page.locator(".ticket-grid > .ticket")).to_have_count(6)
                expect(self.page.locator(".ticket code")).to_have_count(0)

    def test_reopening_order_reads_current_ticket_status(self):
        order = fixture_order("mock", "PAID", "SUCCEEDED")
        self.fixture.orders = [order]
        self.open("customer")
        self.view("orders")
        self.page.get_by_role("button", name="Подробнее", exact=True).click()
        expect(self.page.locator(".ticket code")).to_have_text("private-fixture-ticket")
        self.page.get_by_role("button", name="Свернуть", exact=True).click()
        expect(self.page.locator(".ticket code")).to_have_count(0)
        order["tickets"][0]["status"] = "REVOKED"
        self.page.get_by_role("button", name="Подробнее", exact=True).click()
        expect(self.page.locator(".ticket-grid")).to_contain_text("Аннулирован")
        expect(self.page.locator(".ticket code")).to_have_count(0)

    def test_catalog_visual_screens(self):
        self.fixture.offers = fixture_offers()[:4]
        self.open()
        expect(self.card("Джаз под открытым небом")).to_be_visible()
        self.screenshot("ui-catalog-desktop")
        self.page.set_viewport_size({"width": 1440, "height": 1440})
        self.screenshot("ui-preview", full_page=False)
        self.page.set_viewport_size({"width": 390, "height": 844})
        self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.screenshot("ui-catalog-mobile")

    def test_search_enter_category_chips_and_reset(self):
        self.open()
        chip = self.page.locator('[data-category="Музыка"]')
        chip.click()
        expect(chip).to_have_attribute("aria-pressed", "true")
        expect(self.page.locator('[data-category=""]')).to_have_attribute("aria-pressed", "false")
        expect(self.page.locator("#content article")).to_have_count(1)
        self.page.locator("#search").fill("ДЖАЗ")
        self.page.locator("#search").press("Enter")
        expect(self.card("Джаз под открытым небом")).to_be_visible()
        self.page.locator("#search").fill("Такого события нет")
        self.page.locator("#search").press("Enter")
        expect(self.page.locator("#content article")).to_have_count(0)
        self.page.locator("#filter-reset").click()
        expect(self.page.locator("#search")).to_have_value("")
        expect(self.page.locator("#category")).to_have_value("")
        expect(self.page.locator('[data-category=""]')).to_have_attribute("aria-pressed", "true")
        expect(self.page.locator("#content article")).to_have_count(6)

    def test_quantity_stepper_limits_and_invalid_typed_value(self):
        self.fixture.offers[0]["available"] = 2
        self.open("customer")
        card = self.card("Джаз под открытым небом")
        quantity = card.get_by_role("spinbutton")
        card.get_by_role("button", name="Уменьшить количество билетов").click()
        expect(quantity).to_have_value("1")
        card.get_by_role("button", name="Увеличить количество билетов").click()
        card.get_by_role("button", name="Увеличить количество билетов").click()
        expect(quantity).to_have_value("2")
        for invalid in ("0", "3", "1.5", ""):
            with self.subTest(invalid=invalid):
                quantity.fill(invalid)
                before = len([request for request in self.fixture.requests if request["path"] == "/api/v1/shop/cart/items"])
                card.get_by_role("button", name="В корзину").click()
                expect(self.page.locator("#refresh")).to_be_enabled()
                after = len([request for request in self.fixture.requests if request["path"] == "/api/v1/shop/cart/items"])
                self.assertEqual(after, before, "Invalid quantity must not submit a mutation")
        quantity.fill("2")
        card.get_by_role("button", name="В корзину").click()
        self.assertEqual(self.fixture.items[0]["quantity"], 2)

    def test_dialog_keyboard_escape_and_focus_return(self):
        self.open()
        opener = self.page.locator("#account").get_by_role("button", name="Войти")
        opener.press("Enter")
        dialog = self.page.locator("#auth")
        expect(dialog).to_be_visible()
        self.assertTrue(dialog.evaluate("el => el.tagName === 'DIALOG' && el.open"))
        email = self.page.locator('#auth-form [name="email"]')
        expect(email).to_be_focused()
        self.screenshot("ui-login", full_page=False)
        self.page.set_viewport_size({"width": 390, "height": 844})
        self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
        self.screenshot("ui-login-mobile", full_page=False)
        self.page.set_viewport_size({"width": 1440, "height": 1080})
        self.page.keyboard.press("Tab")
        expect(self.page.locator('#auth-form [name="password"]')).to_be_focused()
        self.page.keyboard.press("Tab")
        expect(self.page.locator("#auth-submit")).to_be_focused()
        self.page.keyboard.press("Enter")
        expect(email).to_be_focused()
        self.page.keyboard.press("Escape")
        expect(dialog).not_to_be_visible()
        expect(opener).to_be_focused()

    def test_login_error_stays_in_dialog_then_recovers(self):
        self.fixture.fail_login = True
        self.open()
        self.page.locator("#account").get_by_role("button", name="Войти").click()
        self.page.locator('#auth-form [name="email"]').fill("buyer@example.test")
        self.page.locator('#auth-form [name="password"]').fill("valid-password")
        self.page.locator("#auth-submit").click()
        expect(self.page.locator("#auth")).to_be_visible()
        expect(self.page.locator("#auth-submit")).to_be_enabled()
        self.fixture.fail_login = False
        self.page.locator("#auth-submit").click()
        expect(self.page.locator("#auth")).not_to_be_visible()
        expect(self.page.locator("#account")).to_contain_text("Александр")

    def test_registration_and_logout(self):
        self.open()
        self.page.locator("#account").get_by_role("button", name="Войти").click()
        self.page.locator("#auth-toggle").click()
        for key, value in {"name": "Александр", "email": "buyer@example.test", "password": "valid-password"}.items():
            self.page.locator(f'#auth-form [name="{key}"]').fill(value)
        self.page.locator("#auth-submit").click()
        expect(self.page.locator("#auth")).not_to_be_visible()
        self.page.get_by_role("button", name="Выйти").click()
        expect(self.page.locator('nav [data-view="orders"]')).not_to_be_visible()

    def test_role_navigation_and_cabinet_screens(self):
        roles = {None: {"catalog"}, "customer": {"catalog", "cart", "orders"},
                 "vendor": {"catalog", "applications", "offers", "sales"},
                 "admin": {"catalog", "applications", "offers", "orders", "sales"}}
        for role, allowed in roles.items():
            with self.subTest(role=role):
                self.open(role)
                for name in ("catalog", "cart", "orders", "applications", "offers", "sales"):
                    control = self.page.locator(f'nav [data-view="{name}"]')
                    expect(control).to_be_visible() if name in allowed else expect(control).not_to_be_visible()
                if role == "vendor":
                    self.view("offers")
                    expect(self.page.locator('#content [name="description"]')).to_be_visible()
                    self.screenshot("ui-vendor-offers")
                    self.view("sales")
                    expect(self.page.locator("#redeem")).to_be_visible()
                    self.screenshot("ui-vendor-sales")
                elif role == "admin":
                    self.view("applications")
                    expect(self.page.get_by_role("button", name="Одобрить")).to_be_visible()
                    self.screenshot("ui-admin-applications")
                    self.page.get_by_role("button", name="Одобрить").click()
                    expect(self.page.locator("#content")).to_contain_text("Одобрено")

    def test_mobile_organizer_forms_fit_viewport(self):
        self.page.set_viewport_size({"width": 390, "height": 844})
        self.open("vendor")
        for view in ("applications", "offers", "sales"):
            with self.subTest(view=view):
                self.view(view)
                self.assertTrue(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth"))
                self.assertTrue(self.page.locator("main input:visible, main textarea:visible, main select:visible").evaluate_all(
                    "fields => fields.every(el => {const r = el.getBoundingClientRect(); return r.left >= 0 && r.right <= innerWidth})"))
                if view == "offers":
                    self.screenshot("ui-vendor-mobile")

    def test_mock_cart_purchase_uses_idempotency_key_and_private_ticket(self):
        self.open("customer", suffix="/?dev=1")
        self.card("Джаз под открытым небом").get_by_role("button", name="В корзину").click()
        self.view("cart")
        expect(self.page.locator("#content")).to_contain_text("Джаз под открытым небом")
        self.page.get_by_role("button", name="Оплатить тестово").click()
        expect(self.page.locator("#content.orders")).to_contain_text("Оплачен")
        expect(self.page.locator(".order-details .ticket code")).to_have_count(1)
        create = next(request for request in self.fixture.requests if request["path"] == "/api/v1/shop/orders" and request["method"] == "POST")
        self.assertRegex(create["key"], r"^[a-f0-9-]{36}$")
        self.assertNotIn("private-fixture-ticket", self.page.locator("#json").text_content())
        self.screenshot("ui-buyer-tickets")

    def test_diagnostics_require_explicit_developer_mode(self):
        self.open("customer")
        expect(self.page.locator(".diagnostics, #json, #trace, #instances")).to_have_count(0)
        self.card("Джаз под открытым небом").get_by_role("button", name="В корзину", exact=True).click()
        expect(self.page.locator(".diagnostics, #json")).to_have_count(0)
        self.open("customer", suffix="/?dev=1")
        expect(self.page.locator(".diagnostics summary")).to_be_visible()
        self.card("Джаз под открытым небом").get_by_role("button", name="В корзину", exact=True).click()
        expect(self.page.locator("#json")).to_contain_text('"method": "POST"')
        panel = self.page.locator("#json").text_content()
        self.assertIn(TRACE, panel)
        self.page.locator("#refresh").click()
        expect(self.page.locator("#refresh")).to_be_enabled()
        self.assertEqual(panel, self.page.locator("#json").text_content())
        self.open("customer")
        expect(self.page.locator(".diagnostics, #json")).to_have_count(0)

    def test_cart_feedback_preserves_card_and_updates_count(self):
        self.open("customer")
        card = self.card("Джаз под открытым небом")
        card.evaluate("el => el.dataset.stableCard = 'yes'")
        position_before = card.bounding_box()
        document_y_before = position_before["y"] + self.page.evaluate("scrollY")
        card.get_by_role("spinbutton").fill("2")
        card.get_by_role("button", name="В корзину", exact=True).click()
        expect(card).to_have_attribute("data-stable-card", "yes")
        expect(card.get_by_role("button", name="Добавлено", exact=True)).to_have_attribute("data-state", "added")
        expect(self.page.locator('nav [data-view="cart"] .nav-count')).to_have_text("2")
        expect(self.page.locator("#cart-toast")).to_be_visible()
        expect(self.page.locator("#cart-toast-description")).to_contain_text("2 шт.")
        position_after = card.bounding_box()
        document_y_after = position_after["y"] + self.page.evaluate("scrollY")
        self.assertAlmostEqual(document_y_before, document_y_after, delta=2,
                               msg="Adding to cart must not shift the catalogue")
        expect(self.page.locator(".cart-flight")).to_have_count(0)
        self.page.locator("#cart-toast-open").click()
        expect(self.page.locator("#content")).to_have_class("cart")
        expect(self.page.locator("#cart-toast")).to_be_hidden()

        expect(self.page.locator('nav [data-view="cart"]')).to_be_focused()

    def test_cart_feedback_does_not_confirm_failed_request(self):
        self.open("customer")
        self.fixture.fail_cart = True
        card = self.card("Джаз под открытым небом")
        card.get_by_role("button", name="В корзину", exact=True).click()
        expect(self.page.locator("#result")).to_have_class("error")
        expect(card.get_by_role("button", name="В корзину", exact=True)).to_be_enabled()
        expect(card.locator('[aria-busy="true"]')).to_have_count(0)
        expect(self.page.locator("#cart-toast")).to_be_hidden()
        expect(self.page.locator('nav .nav-count')).to_be_hidden()
        self.assertEqual(self.fixture.items, [])
        self.fixture.fail_cart = False
        card.get_by_role("button", name="В корзину", exact=True).click()
        expect(self.page.locator("#cart-toast")).to_be_visible()
        expect(self.page.locator("#result")).to_have_class("success")

    def test_cart_feedback_respects_reduced_motion(self):
        self.page.emulate_media(reduced_motion="reduce")
        self.open("customer")
        card = self.card("Джаз под открытым небом")
        card.hover()
        expect(card).to_have_css("transform", "none")
        card.get_by_role("button", name="В корзину", exact=True).click()
        expect(self.page.locator("#cart-toast")).to_be_visible()
        self.assertEqual(card.evaluate("el => getComputedStyle(el).animationName"), "none")
        self.assertEqual(self.page.evaluate("document.getAnimations().filter(a => a.playState === 'running').length"), 0)
        expect(self.page.locator(".cart-flight")).to_have_count(0)
        self.page.locator("#cart-toast-close").click()
        expect(self.page.locator("#cart-toast")).to_be_hidden()

    def test_mock_payment_error_allows_retry(self):
        self.fixture.orders = [fixture_order()]
        self.open("customer")
        self.view("orders")
        self.page.get_by_label("Сценарий оплаты").select_option("error")
        self.page.get_by_role("button", name="Оплатить тестово").click()
        expect(self.page.locator("#result")).to_have_class("error")
        expect(self.page.get_by_role("button", name="Оплатить тестово")).to_be_enabled()
        self.page.get_by_label("Сценарий оплаты").select_option("success")
        self.page.get_by_role("button", name="Оплатить тестово").click()
        expect(self.page.locator("#content.orders")).to_contain_text("Оплачен")

    def test_remove_last_cart_item_has_no_checkout(self):
        self.open("customer")
        self.card("Джаз под открытым небом").get_by_role("button", name="В корзину").click()
        self.view("cart")
        self.page.get_by_role("button", name="Убрать").click()
        expect(self.page.get_by_role("button", name="Оплатить тестово")).to_have_count(0)
        expect(self.page.locator("#content")).not_to_be_empty()

    def test_sber_body_link_and_return_are_untrusted(self):
        self.fixture.orders = [fixture_order("sber")]
        self.open("customer", "sber-test", suffix="/?dev=1")
        self.view("orders")
        expect(self.page.get_by_label("Сценарий оплаты")).to_have_count(0)
        self.page.get_by_role("button", name="Оплатить на странице Сбера").click()
        link = self.page.get_by_role("link", name="Перейти на страницу Сбера")
        expect(link).to_have_attribute("href", BANK_URL)
        self.assertIn("noreferrer", link.get_attribute("rel"))
        self.assertEqual(link.get_attribute("referrerpolicy"), "no-referrer")
        pay = next(request for request in self.fixture.requests if request["path"].endswith("/pay"))
        self.assertEqual(pay["body"], {})
        self.assertNotIn("ecomtest.sberbank.ru", self.page.locator("#json").text_content())
        self.page.goto(self.base + "/?payment_return=1&orderId=untrusted&status=PAID")
        expect(self.page.locator("#content.orders")).to_contain_text("Ожидает оплаты")
        self.assertEqual(self.page.url, self.base + "/")
        expect(self.page.locator(".ticket code")).to_have_count(0)

    def test_sber_unsafe_and_expired_payment_links_hidden(self):
        order = fixture_order("sber", payment_status="PENDING")
        order["payment"]["form_url"] = "https://other.invalid/payment"
        self.fixture.orders = [order]
        self.open("customer", "sber-test")
        self.view("orders")
        expect(self.page.locator('#content a[href^="https://"]')).to_have_count(0)
        order["status"] = "EXPIRED"
        order["payment"]["form_url"] = BANK_URL
        self.page.locator("#refresh").click()
        expect(self.page.locator("#content")).to_contain_text("Резерв истёк")
        expect(self.page.locator('#content a[href^="https://"]')).to_have_count(0)
        expect(self.page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(0)

    def test_refund_pending_hides_private_ticket_and_new_payment(self):
        order = fixture_order("sber", "PAID", "SUCCEEDED")
        order["refund"] = {"status": "UNKNOWN"}
        self.fixture.orders = [order]
        self.open("customer", "sber-test")
        self.view("orders")
        self.page.get_by_role("button", name="Подробнее").click()
        expect(self.page.locator(".ticket code")).to_have_count(0)
        expect(self.page.get_by_role("button", name="Скопировать код")).to_have_count(0)
        expect(self.page.get_by_role("button", name="Отменить / вернуть")).to_have_count(0)
        expect(self.page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(0)

    def test_empty_and_service_error_can_recover(self):
        self.fixture.offers = []
        self.open()
        expect(self.page.locator("#content article")).to_have_count(0)
        expect(self.page.locator("#content")).not_to_be_empty()
        self.fixture.fail_catalog = True
        self.page.locator("#refresh").click()
        expect(self.page.locator("#result")).to_have_class("error")
        expect(self.page.locator("#content")).to_have_attribute("aria-busy", "false")
        self.fixture.fail_catalog = False
        self.fixture.offers = fixture_offers()
        self.page.locator("#refresh").click()
        expect(self.card("Джаз под открытым небом")).to_be_visible()
        expect(self.page.locator("#content")).to_have_attribute("aria-busy", "false")


def default_browser():
    candidates = [os.getenv("UI_BROWSER"),
                  r"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe",
                  r"C:\Program Files\Google\Chrome\Application\chrome.exe"]
    return next((path for path in candidates if path and Path(path).is_file()), None)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--browser", default=default_browser(), help="Installed Chromium-compatible browser executable")
    parser.add_argument("--screenshots", type=Path, help="Optional directory for reviewed desktop/mobile screens")
    options, remaining = parser.parse_known_args()
    UIBrowserTests.executable = options.browser
    UIBrowserTests.screenshot_dir = options.screenshots
    unittest.main(argv=[__file__, *remaining], verbosity=2)
