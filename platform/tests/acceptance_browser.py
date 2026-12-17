"""Playwright checks against the same fresh HA stack used by the HTTP tests."""

from contextlib import contextmanager
import json
import os
import re
from uuid import uuid4

from acceptance_cases import case, variants


def launch(playwright, browser):
    executable = os.getenv("YANDEX_BROWSER_PATH") if browser == "yandex" else None
    if browser == "yandex" and not executable:
        raise RuntimeError("Set YANDEX_BROWSER_PATH to the installed Yandex Browser executable")
    channel = {"chrome": "chrome", "edge": "msedge"}.get(browser)
    return playwright.chromium.launch(channel=channel, executable_path=executable)


def record_coverage(t, page):
    if not getattr(t.stack, "instrumented_js", None):
        return
    coverage = page.evaluate("() => window.__coverage__ || {}")
    if coverage:
        directory = t.stack.directory / "js-raw"
        directory.mkdir(exist_ok=True)
        (directory / (uuid4().hex + ".json")).write_text(json.dumps(coverage), encoding="utf-8")


@contextmanager
def page_for(t, actor=None, width=1440, developer=False):
    from playwright.sync_api import expect, sync_playwright

    with sync_playwright() as playwright:
        browser = launch(playwright, t.browser)
        t.stack.observations["browser"] = {"name": t.browser, "version": browser.version}
        (t.stack.directory / "browser-version.txt").write_text(f"{t.browser} {browser.version}\n", encoding="utf-8")
        context = browser.new_context(base_url=t.base, viewport={"width": width, "height": 950})
        if actor:
            context.add_cookies([{"name": "nd_session", "value": t.tokens[actor], "url": t.base}])
        page = context.new_page()
        page.set_default_timeout(5000)
        if getattr(t.stack, "instrumented_js", None):
            def instrument(route):
                response = route.fetch(timeout=5000)
                if response.body() != t.stack.original_js:
                    raise AssertionError("app.js served by gateway differs from coverage source")
                headers = {key: value for key, value in response.headers.items()
                           if key not in {"content-length", "content-encoding", "etag", "last-modified"}}
                route.fulfill(status=response.status, headers=headers, body=t.stack.instrumented_js)
            page.route("**/app.js*", instrument)
        try:
            page.goto("/?dev=1" if developer else "/", timeout=5000)
            expect(page.locator("#title")).to_have_text("Каталог")
            yield page
        finally:
            record_coverage(t, page)
            context.close()
            browser.close()


def card(page, title):
    return page.locator("#content article").filter(has=page.get_by_role("heading", name=title, exact=True))


def select_view(page, view):
    page.locator(f'nav [data-view="{view}"]').click()
    page.locator("#content." + view).wait_for()


def filter_city(page, city):
    from playwright.sync_api import expect
    page.locator("#city").fill(city)
    with page.expect_response(lambda response: "/api/v1/shop/catalog?" in response.url) as response:
        page.locator("#filter").click()
    assert response.value.ok, "catalog request failed"
    expect(page.locator("#content")).not_to_contain_text("Загружаем…")


@case("S-02", "sanity")
def public_catalog(t):
    from playwright.sync_api import expect
    visible = t.offer(price_cents=1000)
    draft = t.offer(suffix="draft", status="DRAFT")
    with page_for(t) as page:
        filter_city(page, t.prefix)
        expect(card(page, visible)).to_contain_text(re.compile(r"10,00\s*₽"))
        expect(card(page, draft)).to_have_count(0)
        expect(page.locator("#result")).not_to_have_class("error")
    t.assertEqual([(row["id"], row["price_cents"]) for row in t.catalog(city=t.prefix)], [(visible, 1000)])


@case("E-01", "browser")
def browser_publication(t):
    from playwright.sync_api import expect
    values = t.application()
    with page_for(t, "v1") as page:
        select_view(page, "applications")
        for name, value in values.items():
            page.locator(f'#application [name="{name}"]').fill(value)
        page.get_by_role("button", name="Отправить на проверку").click()
        expect(card(page, t.prefix)).to_contain_text("На проверке")
    with page_for(t, "admin") as page:
        select_view(page, "applications")
        card(page, t.prefix).get_by_role("button", name="Одобрить").click()
        expect(card(page, t.prefix)).to_contain_text("Одобрено")
    with page_for(t) as page:
        filter_city(page, t.prefix)
        expect(card(page, t.prefix)).to_have_count(0)
    with page_for(t, "v1") as page:
        select_view(page, "offers")
        offer = card(page, t.prefix)
        expect(offer).to_contain_text("Черновик")
        for field, value in {"description": "Проверка через браузер", "capacity": "2", "price_cents": "10"}.items():
            offer.locator(f'[name="{field}"]').fill(value)
        offer.get_by_role("button", name="Сохранить").click()
        expect(offer).to_contain_text(re.compile(r"10,00\s*₽"))
        offer.get_by_role("button", name="Опубликовать").click()
        expect(offer).to_contain_text("В продаже")
    with page_for(t) as page:
        filter_city(page, t.prefix)
        expect(card(page, t.prefix)).to_contain_text(re.compile(r"10,00\s*₽"))


def login_browser(page, email, password):
    from playwright.sync_api import expect
    page.locator("#account").get_by_role("button", name="Войти").click()
    page.locator('#auth-form [name="email"]').fill(email)
    page.locator('#auth-form [name="password"]').fill(password)
    page.locator("#auth-submit").click()
    expect(page.locator("#account")).to_contain_text("Покупатель")


def buy(t, assert_stages=False):
    from playwright.sync_api import expect
    a = t.offer()
    b = t.offer("v2", suffix="b", price_cents=90000)
    email = t.prefix + "@example.test"
    password = "browser-fixture-password"
    t.http("/api/v1/auth/register", "POST", {"email": email, "name": "Покупатель", "password": password, "role": "customer"}, expected=201)
    stages = []
    with page_for(t) as page:
        filter_city(page, t.prefix)
        expect(card(page, a)).to_be_visible()
        stages.append("choice")
        login_browser(page, email, password)
        stages.append("sign-in")
        for offer, quantity in ((a, "2"), (b, "1")):
            current = card(page, offer)
            current.get_by_role("spinbutton").fill(quantity)
            with page.expect_response(lambda res: res.url.endswith("/shop/cart/items") and res.request.method == "POST"):
                current.get_by_role("button", name="В корзину").click()
        select_view(page, "cart")
        expect(page.locator("#content.cart")).to_contain_text(re.compile(r"3\s900,00\s*₽"))
        with (
            page.expect_response(lambda res: res.url.endswith("/shop/orders") and res.request.method == "POST") as reservation,
            page.expect_response(lambda res: res.url.endswith("/pay") and res.request.method == "POST") as payment,
        ):
            page.get_by_role("button", name="Оплатить тестово").click()
        order_id = reservation.value.json()["order"]["id"]
        stages.append("pay")
        expect(page.locator("#content.orders")).to_contain_text("Оплачен")
        codes = page.locator(".order-details .ticket code")
        expect(codes).to_have_count(3)
        stages.append("ticket")
        actual = payment.value.json()
        order = actual["order"]
        t.assertEqual(order["id"], order_id)
        t.assertEqual(set(codes.all_text_contents()), {ticket["code"] for ticket in order["tickets"]})
    from acceptance_cases import assert_paid
    assert_paid(t, order, a, b)
    if assert_stages:
        t.stack.observations[t.name] = {"observed": stages, "maximum": 4}
        t.assertLessEqual(len(stages), 4, "observed required stages: " + ", ".join(stages))
    else:
        t.mail(order_id, "order.paid", actual["trace_id"], seconds=15)


@case("E-02", "browser")
def browser_purchase(t):
    buy(t)


@case("E-02-NFR-8", "browser")
def purchase_stages(t):
    # Use the same visible flow in a fresh account to avoid history masking UI stages.
    buy(t, assert_stages=True)


@case("E-03", "browser")
def browser_refund(t):
    from acceptance_cases import assert_cancelled
    from playwright.sync_api import expect
    a, b, order = t.control_order("PAID")
    with page_for(t, "c1") as page:
        select_view(page, "orders")
        page.get_by_role("button", name="Отменить / вернуть").click()
        expect(page.locator("#content.orders")).to_contain_text("Отменён")
        record_coverage(t, page)
        page.reload(timeout=5000)
        select_view(page, "orders")
        expect(page.locator("#content.orders")).to_contain_text("Отменён")
        page.get_by_role("button", name="Подробнее").click()
        expect(page.get_by_text("Билет · Аннулирован", exact=True)).to_have_count(3)
        expect(page.get_by_role("button", name="Оплатить тестово")).to_have_count(0)
    after = t.shop("orders/" + order["id"], actor="c1")["order"]
    assert_cancelled(t, after, (a, b), True)
    t.order_change(after, "pay", expected=409, code="INVALID_STATE")


@case("E-04", "browser")
def browser_redeem(t):
    from playwright.sync_api import expect
    a, _, order = t.control_order("PAID")
    ticket = next(row for row in order["tickets"] if row["offer_id"] == a)
    with page_for(t, "v1") as page:
        select_view(page, "sales")
        totals = page.locator("#content .price")
        expect(totals).to_be_visible()
        previous = totals.inner_text()
        for expected in ("success", "error"):
            page.locator('#redeem input[name="code"]').fill(ticket["code"])
            page.get_by_role("button", name="Погасить билет").click()
            expect(page.locator("#result")).to_have_class(expected)
        expect(totals).to_have_text(previous)
    t.assertEqual(len(t.events(order["id"], "ticket.redeemed")), 1)
    current = t.shop("orders/" + order["id"], actor="c1")["order"]
    t.assertEqual(next(row["status"] for row in current["tickets"] if row["code"] == ticket["code"]), "REDEEMED")


@case("E-05", "browser")
def browser_retry_payment(t):
    from acceptance_cases import assert_paid
    from playwright.sync_api import expect
    a, b, order = t.control_order()
    with page_for(t, "c1") as page:
        select_view(page, "orders")
        scenario = page.get_by_label("Сценарий оплаты")
        pay = page.get_by_role("button", name="Оплатить тестово")
        scenario.select_option("error")
        pay.click()
        expect(page.locator("#result")).to_have_class("error")
        expect(pay).to_be_enabled()
        t.assertEqual(t.effects(order["id"]), [])
        scenario.select_option("success")
        pay.click()
        expect(page.locator("#content.orders")).to_contain_text("Оплачен")
        page.get_by_role("button", name="Подробнее").click()
        expect(page.get_by_text("Билет · Действителен", exact=True)).to_have_count(3)
    after = t.shop("orders/" + order["id"], actor="c1")["order"]
    assert_paid(t, after, a, b)


@case("E-05-cart", "browser")
def browser_retry_cart_payment(t):
    from acceptance_cases import assert_paid
    from playwright.sync_api import expect

    a, b = t.control_cart()
    with page_for(t, "c1") as page:
        select_view(page, "cart")
        page.get_by_label("Сценарий оплаты").select_option("error")
        page.get_by_role("button", name="Оплатить тестово").click()
        expect(page.locator("#result")).to_have_class("error")
        expect(page.locator("#content.orders")).to_contain_text("Ожидает оплаты")
        reserved, = t.shop("orders", actor="c1")["orders"]
        t.assertEqual(reserved["status"], "RESERVED")
        t.assertEqual(t.effects(reserved["id"]), [])

        page.get_by_label("Сценарий оплаты").select_option("success")
        page.get_by_role("button", name="Оплатить тестово").click()
        expect(page.locator(".order-details .ticket code")).to_have_count(3)
    orders = t.shop("orders", actor="c1")["orders"]
    t.assertEqual([order["id"] for order in orders], [reserved["id"]])
    assert_paid(t, t.shop("orders/" + reserved["id"], actor="c1")["order"], a, b)


@variants("E-06", {str(width): width for width in (360, 390, 1440)}, "browser")
def responsive_login(t, width):
    from playwright.sync_api import expect
    city = "Город " + t.prefix[-6:]
    t.offer(title="Выставка", city=city, category="Культура")
    with page_for(t, width=width) as page:
        filter_city(page, city)
        t.assertTrue(page.evaluate("document.documentElement.scrollWidth <= window.innerWidth"))
        page.locator("#account").get_by_role("button", name="Войти").press("Enter")
        email = page.locator('#auth-form [name="email"]')
        password = page.locator('#auth-form [name="password"]')
        submit = page.locator("#auth-submit")
        expect(email).to_be_focused()
        page.keyboard.press("Tab")
        expect(password).to_be_focused()
        page.keyboard.press("Tab")
        expect(submit).to_be_focused()
        t.assertTrue(submit.evaluate("(element) => element.matches(':focus-visible')"))
        for first, second in ((email, password), (password, submit)):
            x, y = first.bounding_box(), second.bounding_box()
            t.assertTrue(x["x"] + x["width"] <= y["x"] or y["x"] + y["width"] <= x["x"]
                         or x["y"] + x["height"] <= y["y"] or y["y"] + y["height"] <= x["y"])
        page.keyboard.press("Enter")
        expect(email).to_be_focused()
        t.assertTrue(email.evaluate("(element) => element.validity.valueMissing && element.validationMessage.length > 0"))
        t.assertTrue(page.evaluate("document.documentElement.scrollWidth <= window.innerWidth"))


@variants("E-06", {"long-title-360": 360, "long-title-390": 390}, "browser")
def responsive_long_title(t, width):
    from playwright.sync_api import expect
    city = "Город " + t.prefix[-6:]
    title = "Сверхдлинноеназваниесобытиябезпробелов" * 2
    t.offer(title=title, city=city, category="Культура")
    with page_for(t, width=width) as page:
        filter_city(page, city)
        expect(card(page, title)).to_be_visible()
        size = page.evaluate("() => ({viewport: window.innerWidth, document: document.documentElement.scrollWidth})")
        t.stack.observations[t.name] = size
        t.assertLessEqual(size["document"], size["viewport"])


@case("N-22", "browser")
def browser_text_escaping(t):
    from playwright.sync_api import expect
    markup = '<img src="/acceptance-inert-image" data-probe="literal">'
    t.offer(title=markup)
    with page_for(t) as page:
        fetched = []
        page.on("request", lambda req: fetched.append(req.url) if req.url.endswith("/acceptance-inert-image") else None)
        filter_city(page, t.prefix)
        expect(card(page, markup)).to_be_visible()
        expect(page.locator("#content [data-probe=literal]")).to_have_count(0)
        t.assertEqual(fetched, [])
        page.locator("#account").get_by_role("button", name="Войти").click()
        expect(page.locator("#auth-form")).to_be_visible()


@case("UI-register-logout", "browser")
def browser_account(t):
    from playwright.sync_api import expect
    with page_for(t) as page:
        page.locator("#account").get_by_role("button", name="Войти").click()
        page.locator("#auth-toggle").click()
        for name, value in {"email": t.prefix + "@example.test", "password": "Valid-password", "name": "Покупатель"}.items():
            page.locator(f'#auth-form [name="{name}"]').fill(value)
        page.locator("#auth-submit").click()
        expect(page.locator("#auth")).to_be_hidden()
        page.get_by_role("button", name="Выйти").click()
        expect(page.locator("#account").get_by_role("button", name="Войти")).to_be_visible()
        expect(page.locator('nav [data-view="orders"]')).to_be_hidden()


@case("UI-admin-reject", "browser")
def browser_reject(t):
    from playwright.sync_api import expect
    t.pending()
    with page_for(t, "admin") as page:
        select_view(page, "applications")
        application = card(page, t.prefix)
        application.get_by_role("button", name="Отклонить").click()
        reason = application.get_by_label("Причина отклонения")
        expect(reason).to_be_focused()
        reason.fill("Нет документов")
        application.get_by_role("button", name="Подтвердить отказ").click()
        expect(application).to_contain_text("Отклонено")


@case("UI-remove-last-item", "browser")
def browser_empty_cart(t):
    from playwright.sync_api import expect
    t.actors("c1")
    offer = t.offer()
    t.cart_item(offer, 1)
    with page_for(t, "c1") as page:
        select_view(page, "cart")
        card(page, offer).get_by_role("button", name="Убрать").click()
        expect(page.locator("#content")).to_contain_text("В корзине пока нет билетов")
        expect(page.get_by_role("button", name="Оплатить тестово")).to_have_count(0)


@case("UI-payment-diagnostics", "browser")
def browser_payment_diagnostics(t):
    t.actors("c1", "v1")
    a, _, order = t.control_order("PAID")
    ticket = next(item for item in order["tickets"] if item["offer_id"] == a)
    with page_for(t, "c1", developer=True) as page:
        select_view(page, "orders")
        page.get_by_role("button", name="Подробнее").click()
        panel = page.locator("#json").text_content()
        t.assertFalse(any(item["code"] in panel for item in order["tickets"]), "ticket code in diagnostics")
    with page_for(t, "v1", developer=True) as page:
        select_view(page, "sales")
        page.locator('#redeem input[name="code"]').fill(ticket["code"])
        page.get_by_role("button", name="Погасить билет").click()
        from playwright.sync_api import expect
        expect(page.locator("#result")).to_have_class("success")
        t.assertFalse(ticket["code"] in page.locator("#json").text_content(), "redemption path exposes ticket code")


def sber_browser_fixture(page, t, status="NOT_STARTED", refund=None, link=None):
    """Local HTTP contract fixture; no request is sent to a payment gateway."""
    from urllib.parse import urlsplit
    payment_url = "https://ecomtest.sberbank.ru/pp/pay_ru?orderId=a67b0ced-c9a4-4cfb-bce3-b9595afaafc1"
    order = {"id": "browser-sber-order", "status": "RESERVED", "created_at": "2026-01-01T10:00:00Z",
             "total_cents": 1000, "items": [], "tickets": [],
             "payment": {"provider": "sber", "environment": "test", "status": status}}
    if status in ("SUCCEEDED", "CANCELLED", "REFUNDED"):
        order["status"] = "PAID" if status == "SUCCEEDED" else "CANCELLED"
    if link:
        order["payment"]["form_url"] = payment_url if link is True else link
    if refund:
        order["status"] = "PAID"
        order["refund"] = {"status": refund}
        order["tickets"] = [{"status": "VALID", "code": "fixture-private-ticket"}]
        if refund in ("REFUNDED", "CANCELLED"):
            order["status"] = "CANCELLED"
            order["payment"]["status"] = refund
            order["tickets"][0]["status"] = "REVOKED"
    state = {"order": order, "mode": "sber-test", "pay_bodies": [], "refreshes": 0, "paid_on_refresh": False, "bank_requests": []}

    def shop(route):
        request = route.request
        path = urlsplit(request.url).path.removeprefix("/api/v1/shop/")
        if path == "catalog":
            data = {"offers": []}
        elif path == "cart":
            data = {"cart": {"items": [{"offer_id": "fixture-offer", "title": "Билет", "quantity": 1, "total_cents": 1000}], "total_cents": 1000}}
        elif path == "orders" and request.method == "GET":
            data = {"orders": [order]}
        elif path == "orders":
            data = {"order": order}
        elif path == "orders/browser-sber-order/pay":
            state["pay_bodies"].append(request.post_data_json)
            if order["payment"].get("final") is True or order["payment"]["status"] == "NOT_STARTED":
                order["payment"]["attempt_number"] = order["payment"].get("attempt_number", 0) + 1
            order["payment"].update(status="PENDING", final=False, form_url=payment_url)
            data = {"order": order}
        elif path == "orders/browser-sber-order":
            state["refreshes"] += 1
            if state["paid_on_refresh"]:
                order["status"] = "PAID"
                order["payment"] = {"provider": "sber", "environment": "test", "status": "SUCCEEDED"}
                order["tickets"] = [{"status": "VALID", "code": "fixture-private-ticket"}]
            data = {"order": order}
        else:
            raise AssertionError("unexpected shop operation in bank browser fixture")
        route.fulfill(json={**data, "payment_mode": state["mode"], "demo": True, "trace_id": "0" * 32})

    def bank(route):
        state["bank_requests"].append({"no_referrer": not route.request.headers.get("referer")})
        route.fulfill(content_type="text/html", body="<p>Local hosted-page navigation fixture</p>")

    page.route("**/api/v1/shop/**", shop)
    page.route("https://ecomtest.sberbank.ru/**", bank)
    return state


@case("UI-sber-cart-return", "browser")
def browser_sber_cart_return(t):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1", developer=True) as page:
        state = sber_browser_fixture(page, t)
        select_view(page, "cart")
        expect(page.get_by_label("Сценарий оплаты")).to_have_count(0)
        page.get_by_role("button", name="Оплатить на странице Сбера").click()
        link = page.get_by_role("link", name="Перейти на страницу Сбера")
        expect(link).to_be_visible()
        t.assertTrue(state["pay_bodies"] == [{}], "bank payment must not contain client scenario or financial fields")
        panel = page.locator("#json").text_content()
        t.assertFalse("form_url" in panel or "ecomtest.sberbank.ru" in panel, "payment URL in diagnostics")
        record_coverage(t, page)
        link.click()
        page.get_by_text("Local hosted-page navigation fixture").wait_for()
        t.assertTrue(state["bank_requests"] == [{"no_referrer": True}], "bank navigation must be intercepted and omit Referer")
        page.goto(t.base + "/?payment_return=1&orderId=untrusted&status=PAID")
        expect(page.locator("#content.orders")).to_contain_text("Ожидает оплаты")
        t.assertTrue(page.url == t.base + "/", "bank return query must be cleared")
        expect(page.locator(".ticket code")).to_have_count(0)
        state["paid_on_refresh"] = True
        page.get_by_role("button", name="Обновить статус").click()
        expect(page.locator("#content.orders")).to_contain_text("Оплачен")
        expect(page.locator(".order-details .ticket code")).to_have_count(1)
        t.assertEqual(state["refreshes"], 1)


@variants("UI-sber-status", {status: status for status in (
    "NOT_STARTED", "REGISTERING", "PENDING", "DECLINED", "UNKNOWN", "MANUAL_REVIEW", "CANCELLED", "REFUNDED", "SUCCEEDED")}, "browser")
def browser_sber_status(t, status):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        sber_browser_fixture(page, t, status=status, link=status in ("PENDING", "DECLINED"))
        select_view(page, "orders")
        expect(page.get_by_label("Сценарий оплаты")).to_have_count(0)
        expect(page.get_by_role("button", name="Оплатить тестово")).to_have_count(0)
        expect(page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(int(status == "NOT_STARTED"))
        expect(page.locator('#content a[href^="https://"]')).to_have_count(int(status in ("PENDING", "DECLINED")))
        expect(page.get_by_role("button", name="Обновить статус")).to_be_visible()


@variants("UI-sber-refund", {status: status for status in ("PENDING", "UNKNOWN", "MANUAL_REVIEW", "REFUNDED", "CANCELLED", "DECLINED")}, "browser")
def browser_sber_refund(t, status):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status="SUCCEEDED", refund=status)
        if status == "PENDING":
            state["order"]["status"] = "RESERVED"
            state["order"]["payment"]["status"] = "NOT_STARTED"
        select_view(page, "orders")
        page.get_by_role("button", name="Подробнее").click()
        blocked = status in ("PENDING", "UNKNOWN", "MANUAL_REVIEW", "REFUNDED", "CANCELLED")
        expect(page.get_by_role("button", name="Отменить / вернуть")).to_have_count(int(not blocked))
        expect(page.get_by_role("button", name="Скопировать код")).to_have_count(int(not blocked))
        expect(page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(0)
        if status == "REFUNDED":
            expect(page.locator("#content")).to_contain_text("Полный возврат подтверждён")
        elif status == "CANCELLED":
            expect(page.locator("#content")).to_contain_text("Отмена без списания подтверждена")
            t.assertFalse("возврат" in page.locator("#content").text_content().lower(), "cancellation without debit must not claim refund")


@variants("UI-sber-expired", {status: status for status in ("MANUAL_REVIEW", "DECLINED")}, "browser")
def browser_sber_expired(t, status):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status=status, refund="MANUAL_REVIEW" if status == "MANUAL_REVIEW" else "PENDING", link=status == "DECLINED")
        state["order"]["status"] = "EXPIRED"
        select_view(page, "orders")
        expect(page.locator("#content")).to_contain_text("Резерв истёк")
        text = page.locator("#content").text_content()
        t.assertFalse("Билеты появятся" in text or "можно продолжить" in text, "expired payment must not promise tickets or another payment")
        expect(page.locator('#content a[href^="https://"]')).to_have_count(0)
        expect(page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(0)


@variants("UI-sber-final-retry", {status: status for status in ("DECLINED", "CANCELLED")}, "browser")
def browser_sber_final_retry(t, status):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status=status)
        state["order"]["status"] = "RESERVED"
        state["order"]["payment"]["final"] = True
        state["order"]["payment"]["attempt_number"] = 1
        select_view(page, "orders")
        page.get_by_role("button", name="Оплатить на странице Сбера").click()
        expect(page.get_by_role("link", name="Перейти на страницу Сбера")).to_be_visible()
        t.assertTrue(state["pay_bodies"] == [{}], "a verified final attempt can retry without client financial fields")
        payment = state["order"]["payment"]
        t.assertTrue(payment["status"] == "PENDING" and payment["final"] is False and payment["attempt_number"] == 2, "new attempt must increment its number and remain non-final")


@case("UI-sber-unsafe-link", "browser")
def browser_sber_unsafe_link(t):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status="PENDING", link="https://other.invalid/payment")
        select_view(page, "orders")
        expect(page.locator('#content a[href^="https://"]')).to_have_count(0)
        expect(page.locator("#content")).to_contain_text("Ссылка на оплату недоступна")
        t.assertEqual(state["bank_requests"], [])


@case("UI-sber-zero-id", "browser")
def browser_sber_zero_id(t):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status="PENDING", link="https://ecomtest.sberbank.ru/pp/pay_ru?orderId=00000000-0000-0000-0000-000000000000")
        select_view(page, "orders")
        expect(page.locator("#content")).to_contain_text("Ссылка на оплату недоступна")
        expect(page.locator('#content a[href^="https://"]')).to_have_count(0)
        t.assertEqual(state["bank_requests"], [])


@case("UI-sber-pending-final", "browser")
def browser_sber_pending_final(t):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t, status="PENDING", link=True)
        state["order"]["payment"]["final"] = True
        select_view(page, "orders")
        expect(page.get_by_role("button", name="Обновить статус")).to_be_visible()
        expect(page.locator('#content a[href^="https://"]')).to_have_count(0)
        t.assertEqual(state["bank_requests"], [])


@case("UI-sber-return-login", "browser")
def browser_sber_return_login(t):
    from playwright.sync_api import expect
    with page_for(t) as page:
        sber_browser_fixture(page, t, status="PENDING", link=True)
        page.route("**/api/v1/auth/login", lambda route: route.fulfill(json={"user": {"id": "fixture-customer", "name": "Покупатель", "role": "customer"}}))
        page.goto(t.base + "/?payment_return=1&mdOrder=untrusted")
        expect(page.locator("#auth")).to_be_visible()
        t.assertTrue(page.url == t.base + "/", "return query must be cleared before login")
        page.locator('#auth-form [name="email"]').fill("fixture@example.test")
        page.locator('#auth-form [name="password"]').fill("fixture-password")
        page.locator("#auth-submit").click()
        expect(page.locator("#content.orders")).to_contain_text("Ожидает оплаты")
        expect(page.get_by_role("link", name="Перейти на страницу Сбера")).to_be_visible()


@case("UI-sber-legacy-mock", "browser")
def browser_sber_legacy_mock(t):
    from playwright.sync_api import expect
    t.actors("c1")
    with page_for(t, "c1") as page:
        state = sber_browser_fixture(page, t)
        state["order"]["payment"] = {"provider": "mock", "environment": "local", "status": "NOT_STARTED"}
        select_view(page, "orders")
        expect(page.get_by_label("Сценарий оплаты")).to_be_visible()
        expect(page.get_by_role("button", name="Оплатить тестово")).to_be_visible()
        expect(page.get_by_role("button", name="Оплатить на странице Сбера")).to_have_count(0)
        state["mode"] = "unavailable"
        select_view(page, "cart")
        expect(page.get_by_role("button", name="Оплатить тестово")).to_have_count(0)
        expect(page.locator("#content")).to_contain_text("Оплата временно недоступна")
