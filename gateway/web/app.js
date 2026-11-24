"use strict";
const $ = (id) => document.getElementById(id);
const developerMode = new URLSearchParams(location.search).get("dev") === "1";
const developerTools = $("developer-tools");
if (developerMode) developerTools.replaceWith(developerTools.content.cloneNode(true));
else developerTools.remove();
const paymentReturn = new URLSearchParams(location.search).get("payment_return") === "1";
if (paymentReturn) history.replaceState(null, "", "/");
let view = "catalog",
  busy = false,
  user = null,
  registering = false,
  mutationTrace = false;
let lastInteraction = null;
let authOpener = null;
let cartQuantity = null;
let toastTimer;
let toastVersion = 0;
const reducedMotion = window.matchMedia("(prefers-reduced-motion: reduce)");
function motion(element, frames, options = {}) {
  if (reducedMotion.matches || !element?.animate) return null;
  return element.animate(frames, { duration: 420, easing: "cubic-bezier(.25,.1,.25,1)", ...options });
}
function updateCartCount(cart) {
  cartQuantity = cart ? (cart.items || []).reduce((sum, item) => sum + Number(item.quantity || 0), 0) : null;
  const target = document.querySelector('nav [data-view="cart"]');
  let badge = target.querySelector(".nav-count");
  const oldCount = badge?.textContent;
  if (!badge) {
    badge = node("span", undefined, "nav-count");
    badge.setAttribute("aria-hidden", "true");
    target.append(badge);
  }
  badge.textContent = cartQuantity || "";
  badge.hidden = !cartQuantity || user?.role !== "customer";
  if (!badge.hidden && oldCount !== badge.textContent)
    motion(badge, [{ opacity: .55, transform: "scale(.94)" }, { opacity: 1, transform: "scale(1)" }]);
}
function scheduleToastDismiss() {
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => {
    if (!$("cart-toast").matches(":hover, :focus-within")) hideCartToast();
  }, 5500);
}
async function hideCartToast() {
  clearTimeout(toastTimer);
  const version = ++toastVersion;
  const toast = $("cart-toast");
  // Do not leave keyboard focus inside a hidden notification.
  if (toast.contains(document.activeElement)) document.querySelector('nav [data-view="cart"]').focus({ preventScroll: true });
  const animation = motion(toast, [{ opacity: 1 }, { opacity: 0 }], { duration: 280 });
  await animation?.finished.catch(() => {});
  if (version === toastVersion) {
    if (toast.contains(document.activeElement)) document.querySelector('nav [data-view="cart"]').focus({ preventScroll: true });
    toast.hidden = true;
    clearTimeout(toastTimer);
  }
}
function showCartToast(title, quantity) {
  ++toastVersion;
  const toast = $("cart-toast");
  const wasHidden = toast.hidden;
  toast.getAnimations().forEach((animation) => animation.cancel());
  $("cart-toast-description").textContent = title + " · " + quantity + " шт.";
  toast.hidden = false;
  if (wasHidden) motion(toast, [{ opacity: 0, transform: "translateY(8px)" }, { opacity: 1, transform: "translateY(0)" }], { duration: 460 });
  scheduleToastDismiss();
}
const checkoutKeys = {};
const currencyFormat = new Intl.NumberFormat("ru-RU", { style: "currency", currency: "RUB" });
const money = (n) => currencyFormat.format(Number(n || 0) / 100);
function node(tag, text, cls) {
  const el = document.createElement(tag);
  if (text !== undefined) el.textContent = text;
  if (cls) el.className = cls;
  return el;
}
function button(text, fn) {
  const b = node("button", text);
  b.type = "button";
  if (["Оплатить тестово", "Оплатить на странице Сбера"].includes(text)) b.className = "primary";
  if (text === "Отменить / вернуть") b.className = "quiet-danger";
  b.disabled = busy;
  if (busy) b.dataset.busyDisabled = "true";
  b.onclick = () => run(fn);
  return b;
}
async function run(fn) {
  if (busy) return;
  lastInteraction = document.activeElement;
  busy = true;
  document.querySelectorAll("button:not(:disabled)").forEach((b) => {
    b.dataset.busyDisabled = "true";
    b.disabled = true;
  });
  try {
    await fn();
  } catch (e) {
    const message = e.userFacing
      ? e.message
      : "Не удалось связаться с сервисом. Проверьте соединение и повторите действие.";
    $("result").textContent = message;
    $("result").className = "error";
    if ($("auth").open) {
      $("auth-result").textContent = message;
      $("auth-result").hidden = false;
    }
  } finally {
    busy = false;
    document.querySelectorAll("button[data-busy-disabled]").forEach((b) => {
      b.disabled = false;
      delete b.dataset.busyDisabled;
    });
    if (document.activeElement === document.body && lastInteraction?.isConnected && !lastInteraction.disabled && lastInteraction.getClientRects().length)
      lastInteraction.focus({ preventScroll: true });
  }
}
// Backend diagnostics stay in the collapsed panel; customer copy is fixed here.
function userError(data, status, path) {
  const messages = {
    UNAUTHENTICATED: "Войдите в аккаунт, чтобы продолжить.",
    FORBIDDEN:
      "В этом аккаунте действие недоступно. Проверьте, под какой ролью вы вошли.",
    IDENTITY_UNAVAILABLE: "Сервис входа временно недоступен. Попробуйте позже.",
    UNAVAILABLE: "Сервис временно недоступен. Повторите действие через минуту.",
    DEPENDENCY_ERROR:
      "Сервис временно недоступен. Повторите действие через минуту.",
    DEADLINE_EXCEEDED:
      "Сервис не успел ответить. Обновите заказ перед повторной попыткой.",
    NOT_FOUND: "Запись больше не доступна. Обновите раздел.",
    UNKNOWN_OPERATION: "Действие недоступно. Обновите страницу.",
    INVALID_STATE:
      "Состояние заказа изменилось. Обновите раздел перед следующим действием.",
    UNAVAILABLE_CAPACITY:
      "Билетов в таком количестве уже нет. Уменьшите количество или выберите другое событие.",
    INSUFFICIENT_STOCK:
      "Билетов в таком количестве уже нет. Уменьшите количество.",
    RESERVATION_EXPIRED:
      "Время резерва истекло. Добавьте билеты в корзину и оформите новый заказ.",
    CANCELLATION_PENDING:
      "Результат отмены не подтверждён. Обновите статус заказа; билет временно недоступен.",
    REFUND_PENDING:
      "Результат возврата не подтверждён. Обновите статус заказа; билет временно недоступен.",
    PAYMENT_PENDING:
      "Результат оплаты ещё уточняется. Обновите заказ через минуту.",
    RECONCILIATION_TIMEOUT:
      "Не удалось уточнить результат отмены или возврата. Обновите статус заказа позже; билет временно недоступен.",
    RECONCILIATION_FAILED:
      "Результат отмены или возврата не подтверждён. Обновите статус заказа позже; билет временно недоступен.",
    MOCK_TIMEOUT:
      "Тестовая оплата не ответила вовремя. Обновите заказ перед повторной попыткой; деньги не списываются.",
    MOCK_FAILED:
      "Тестовая платёжная служба недоступна. Попробуйте позже; деньги не списываются.",
    MOCK_DECLINED:
      "Тестовый платёж отклонён. Выберите сценарий «Успех» и повторите оплату; деньги не списываются.",
    MOCK_PROVIDER_ERROR:
      "Тестовый платёж отклонён. Выберите сценарий «Успех» и повторите оплату.",
    PAYMENT_FAILED:
      "Оплата не прошла. Обновите статус заказа перед повторной попыткой.",
    PAYMENT_CONFIGURATION_ERROR: "Оплата временно недоступна. Обратитесь к владельцу стенда.",
    PAYMENT_PROVIDER_ERROR: "Платёжная служба временно недоступна. Обновите статус заказа позже.",
    SCENARIO_NOT_ALLOWED: "Обновите страницу: для банковской оплаты тестовый сценарий не выбирается.",
    MANUAL_REVIEW: "Результат операции требует проверки оператором. Обновите статус заказа позже.",
    TICKET_ALREADY_REDEEMED:
      "Билет уже использован. Повторное погашение и возврат недоступны.",
    INVALID_TICKET_STATE:
      "Этот билет нельзя погасить. Проверьте статус заказа и билета.",
    INVALID_JSON:
      "Не удалось отправить форму. Обновите страницу и заполните её снова.",
    INVALID_ARGUMENT: "Проверьте заполненные поля и повторите действие.",
    INVALID_ID: "Запись недоступна. Обновите раздел и выберите её снова.",
    INVALID_SCENARIO: "Выберите доступный сценарий тестовой оплаты.",
    REQUIRED_FIELDS: "Заполните все обязательные поля.",
    REASON_REQUIRED: "Укажите причину отклонения заявки.",
    INVALID_INN: "Укажите ИНН: 10 или 12 цифр.",
    INVALID_OGRN: "Укажите ОГРН: 13 или 15 цифр.",
    INVALID_BIK: "Укажите БИК: 9 цифр.",
    INVALID_ACCOUNT: "Укажите расчётный счёт: 20 цифр.",
    INCOMPLETE_OFFER:
      "Заполните название, описание, город, категорию, цену и количество билетов перед публикацией.",
    INVALID_AMOUNT_OR_CAPACITY:
      "Укажите положительную цену и целое количество билетов.",
    INVALID_QUANTITY: "Укажите целое количество билетов от 1 до 20.",
    INVALID_EVENT_DETAILS: "Проверьте дату события и ссылку на фотографию. Нужна полная HTTPS-ссылка без логина и пароля.",
    IDEMPOTENCY_KEY_REQUIRED:
      "Не удалось оформить заказ. Обновите корзину и повторите попытку.",
    EMPTY_CART: "Корзина пуста. Сначала выберите событие в афише.",
    EMAIL_EXISTS:
      "Аккаунт с этой почтой уже существует. Войдите или используйте другой адрес.",
    RATE_LIMITED:
      "Слишком много попыток входа. Подождите минуту и попробуйте снова.",
    INVALID_CREDENTIALS:
      path === "auth/register"
        ? "Проверьте почту, имя и пароль. Пароль должен содержать не менее 8 символов."
        : "Не удалось войти. Проверьте электронную почту и пароль.",
  };
  if (Object.hasOwn(messages, data.code)) return messages[data.code];
  if (status === 401) return messages.UNAUTHENTICATED;
  if (status === 403) return messages.FORBIDDEN;
  if (status === 429) return messages.RATE_LIMITED;
  return "Не удалось выполнить действие. Обновите раздел и попробуйте ещё раз.";
}
async function api(path, method = "GET", body, key, feedback = true) {
  const headers = {};
  if (body) headers["Content-Type"] = "application/json";
  if (key) headers["Idempotency-Key"] = key;
  const response = await fetch(
    (path.startsWith("auth/") ? "/api/v1/" : "/api/v1/shop/") + path,
    { method, headers, body: body ? JSON.stringify(body) : undefined, signal: AbortSignal.timeout(15000) },
  );
  const data = response.status === 204 ? {} : await response.json();
  if (!path.startsWith("auth/") && (method !== "GET" || !mutationTrace)) {
    if (method !== "GET") mutationTrace = true;
    if (developerMode) $("json").textContent = JSON.stringify(
      { method, path: path.startsWith("tickets/") ? "tickets/{code}/redeem" : path, response: diagnosticData(data) },
      null,
      2,
    );
    if (feedback) {
      $("result").textContent = response.ok
        ? method === "GET"
          ? ""
          : "Готово."
        : userError(data, response.status, path);
      $("result").className = response.ok ? "success" : "error";
    }
    if (developerMode) {
      $("instances").textContent =
        "Gateway: " +
        (response.headers.get("X-Gateway-Instance") || "—") +
        " · Order: " +
        (response.headers.get("X-Order-Instance") || "—");
      $("trace").hidden = !/^[a-f0-9]{32}$/.test(data.trace_id || "");
      $("trace").href =
        "http://localhost:16686/trace/" + encodeURIComponent(data.trace_id || "");
    }
  }
  if (!response.ok) {
    const error = new Error(userError(data, response.status, path));
    error.userFacing = true;
    throw error;
  }
  if (feedback && method !== "GET") {
    $("result").textContent = "Готово.";
    $("result").className = "success";
  }
  return data;
}
function diagnosticData(value) {
  const allowed = new Set(["order", "orders", "offers", "cart", "items", "sales", "tickets", "payment", "refund", "status", "provider", "environment", "attempt_number", "final", "quantity", "amount_cents", "price_cents", "total_cents", "gross_cents", "net_cents", "commission_cents", "capacity", "available", "count", "trace_id", "demo"]);
  if (Array.isArray(value)) return value.map(diagnosticData);
  if (value && typeof value === "object")
    return Object.fromEntries(Object.entries(value).filter(([key]) => allowed.has(key)).map(([key, child]) => [key, diagnosticData(child)]));
  return value;
}
const idpath = (id) => encodeURIComponent(id);
function row(title, detail) {
  const row = node("article", undefined, "row"),
    info = node("div"),
    actions = node("div", undefined, "actions");
  info.append(node("h3", title), node("div", detail, "muted"));
  row.style.setProperty("--enter-delay", Math.min($("content").childElementCount, 3) * 20 + "ms");
  row.append(info, actions);
  $("content").append(row);
  return { row, info, actions };
}
function statusBadge(parent, status) {
  const badge = node("span", statusText(status), "status-badge");
  badge.dataset.status = status;
  parent.prepend(badge);
}
function emptyState(title, description, action, label = "Открыть афишу") {
  const box = node("div", undefined, "empty-state");
  const symbol = node("span", "↗", "empty-symbol");
  symbol.setAttribute("aria-hidden", "true");
  box.append(symbol, node("h3", title), node("p", description, "muted"));
  if (action) box.append(button(label, action));
  $("content").append(box);
}
function loadingState() {
  $("content").replaceChildren();
  $("content").setAttribute("aria-busy", "true");
  if (view === "catalog") {
    for (let i = 0; i < 3; i++) {
      const skeleton = node("div", undefined, "skeleton-card");
      skeleton.setAttribute("aria-hidden", "true");
      skeleton.append(node("div"), node("span"), node("span"));
      $("content").append(skeleton);
    }
  } else $("content").append(node("p", "Загружаем…", "muted"));
}
function eventArtwork(category) {
  const art = node("div", undefined, "event-art");
  const value = (category || "").toLocaleLowerCase("ru");
  art.dataset.theme = /музык|концерт|джаз/.test(value) ? "music"
    : /театр|спектакл/.test(value) ? "theatre"
      : /выстав|искусств|культур/.test(value) ? "art"
        : /спорт|бег|йог/.test(value) ? "sport" : "other";
  art.setAttribute("aria-hidden", "true");
  art.append(node("span", category || "Впечатления", "art-label"));
  for (const name of ["one", "two", "three"])
    art.append(node("span", undefined, "art-shape shape-" + name));
  art.append(node("span", "↗", "art-arrow"));
  return art;
}
const eventDate = (value) => value && Number.isFinite(Date.parse(value))
  ? new Intl.DateTimeFormat("ru-RU", { day: "numeric", month: "long", hour: "2-digit", minute: "2-digit" }).format(new Date(value)) : "Дата уточняется";
function eventImage(offer) {
  if (!offer.image_url) return eventArtwork(offer.category);
  try {
    const url = new URL(offer.image_url);
    if (url.protocol !== "https:" || url.username || url.password || url.hash) return eventArtwork(offer.category);
    const image = node("img", undefined, "event-photo");
    image.alt = "";
    image.loading = "lazy";
    image.decoding = "async";
    image.referrerPolicy = "no-referrer";
    image.onerror = () => image.replaceWith(eventArtwork(offer.category));
    image.src = url.href;
    return image;
  } catch { return eventArtwork(offer.category); }
}
// Extra illustrations belong only to the original demo events; the API still stores one cover.
const demoGallery = {
  "offer-demo-1": [
    ["photo-1447433553548-2fc162393482", "Туманность Ориона", "NASA", "https://unsplash.com/photos/CzigtQ8gPi4"],
    ["photo-1604423477447-70dd36d47c61", "Звёзды и туманности", "Arnaud Mariat", "https://unsplash.com/photos/OMj98kMI2dE"],
  ],
  "offer-demo-2": [
    ["photo-1611013621103-91e10668a120", "Работа с глиной", "Earl Wilcox", "https://unsplash.com/photos/y3W0CzO063w"],
    ["photo-1536936812504-0e77dc3f0b40", "Керамические чашки", "Katja Vogt", "https://unsplash.com/photos/CipURjPCXOo"],
  ],
  "offer-demo-3": [
    ["photo-1668186059094-1156e9ff2516", "Лесная тропа", "Phil Lev", "https://unsplash.com/photos/EBBRm0QX3ZY"],
    ["photo-1636166232478-841d0ee3a31f", "Прогулка среди деревьев", "Peace Creative", "https://unsplash.com/photos/iHE3JU6i2Pk"],
  ],
};
function eventGallery(offer) {
  const extras = demoGallery[offer.id || offer.offer_id] || [];
  const photos = [
    { src: offer.image_url, caption: extras.length ? "Иллюстрация демо-события" : "" },
    ...extras.map(([photo, caption, author, source]) => ({
      src: "https://images.unsplash.com/" + photo + "?auto=format&fit=crop&w=1200&q=80", caption, author, source,
    })),
  ];
  const gallery = node("section", undefined, "event-gallery");
  gallery.setAttribute("aria-label", "Фотографии события");
  if (photos.length > 1) gallery.setAttribute("aria-roledescription", "карусель");
  const track = node("div", undefined, "gallery-track");
  if (photos.length > 1) track.tabIndex = 0;
  track.setAttribute("aria-label", photos.length > 1 ? "Фото события. Используйте стрелки влево и вправо для просмотра" : "Фото события");
  for (const [index, photo] of photos.entries()) {
    const slide = node("div", undefined, "gallery-slide");
    slide.setAttribute("role", "group");
    slide.setAttribute("aria-label", "Фото " + (index + 1) + " из " + photos.length);
    const image = eventImage({ ...offer, image_url: photo.src });
    if (image.tagName === "IMG") {
      image.alt = photo.caption || offer.title;
      image.loading = index === 0 ? "eager" : "lazy";
      image.draggable = false;
    }
    slide.append(image);
    track.append(slide);
  }
  gallery.append(track);
  if (photos.length < 2) return gallery;
  let active = 0;
  const controls = node("div", undefined, "gallery-controls");
  const previous = node("button", "←"), next = node("button", "→");
  const counter = node("span", undefined, "gallery-counter");
  counter.setAttribute("aria-live", "polite");
  counter.setAttribute("aria-atomic", "true");
  const caption = node("p", undefined, "gallery-caption");
  function update() {
    counter.textContent = (active + 1) + " / " + photos.length;
    counter.setAttribute("aria-label", "Фото " + (active + 1) + " из " + photos.length);
    const photo = photos[active];
    caption.replaceChildren(document.createTextNode(photo.caption));
    if (photo.source) {
      const credit = node("a", photo.author);
      credit.href = photo.source; credit.target = "_blank"; credit.rel = "noopener noreferrer";
      caption.append(document.createTextNode(" · Фото: "), credit);
    }
  }
  function move(delta) {
    const current = Math.round(track.scrollLeft / (track.clientWidth || 1));
    const index = (current + delta + photos.length) % photos.length;
    track.scrollTo({ left: index * track.clientWidth, behavior: reducedMotion.matches ? "instant" : "smooth" });
  }
  for (const [control, delta, label] of [[previous, -1, "Предыдущее фото"], [next, 1, "Следующее фото"]]) {
    control.type = "button";
    control.setAttribute("aria-label", label);
    control.onclick = () => move(delta);
  }
  track.onkeydown = (event) => {
    if (!["ArrowLeft", "ArrowRight"].includes(event.key) || event.altKey || event.ctrlKey || event.metaKey) return;
    event.preventDefault();
    move(event.key === "ArrowLeft" ? -1 : 1);
  };
  track.onscroll = () => {
    const index = Math.max(0, Math.min(photos.length - 1, Math.round(track.scrollLeft / (track.clientWidth || 1))));
    if (index !== active) { active = index; update(); }
  };
  controls.append(previous, counter, next);
  gallery.append(controls, caption);
  update();
  return gallery;
}
function eventDetailsButton(item, context, cls = "") {
  const detail = button("О событии", async () => {
    const catalog = await api("catalog");
    const offer = (catalog.offers || []).find((offer) => offer.id === item.offer_id);
    showEvent(offer || { ...item, title: item.title || "Билет на событие", category: item.category || "Событие", city: item.city || "Город уточняется", description: "Событие больше не отображается в афише. Подробное описание сейчас недоступно." }, null, context);
  });
  detail.className = "event-detail-button " + cls;
  detail.setAttribute("aria-haspopup", "dialog");
  return detail;
}
function openProductDialog(dialog) {
  const opener = lastInteraction;
  dialog.addEventListener("close", () => requestAnimationFrame(() => {
    if (dialog.returnValue !== "choose" && opener?.isConnected && !opener.disabled) opener.focus({ preventScroll: true });
  }), { once: true });
  dialog.returnValue = "";
  dialog.showModal();
  dialog.querySelectorAll("button").forEach((b) => { b.disabled = false; });
}
function showEvent(offer, quantity, context = "catalog") {
  const content = $("event-detail-content");
  content.replaceChildren(eventGallery(offer));
  const title = node("h2", offer.title); title.id = "event-title";
  content.append(node("p", offer.category + " · " + offer.city, "eyebrow"), title,
    node("p", eventDate(offer.starts_at) + " · " + (offer.venue || "Площадка уточняется"), "event-facts"));
  if (offer.address) content.append(node("p", offer.address, "muted"));
  content.append(node("p", offer.description || "Описание готовится.", "event-full-description"));
  if (offer.price_cents != null) content.append(node("p", money(offer.price_cents) + " за билет", "price"));
  content.append(node("p", "Неоплаченный резерв действует 15 минут. Возврат доступен до использования билета. Текущая касса работает в тестовой среде.", "muted"));
  if (context !== "catalog") {
    const back = node("button", context === "cart" ? "Вернуться в корзину" : "Вернуться к билетам", "primary");
    back.type = "button";
    back.onclick = () => $("event-details").close();
    content.append(back);
  } else if ((!user || user.role === "customer") && Number(offer.available) > 0) {
    const choose = node("button", "Выбрать билеты", "primary");
    choose.type = "button";
    choose.onclick = () => { $("event-details").close("choose"); quantity.focus(); };
    content.append(choose);
  }
  openProductDialog($("event-details"));
}
function confirmCancellation(order) {
  const refund = order.status === "PAID";
  $("confirm-title").textContent = refund ? "Вернуть билеты?" : "Отменить заказ?";
  $("confirm-description").textContent = refund
    ? "Сумма заказа: " + money(order.total_cents) + ". После отправки запроса использование билетов будет приостановлено до подтверждения возврата. Использованный билет вернуть нельзя."
    : "Зарезервированные места будут освобождены. Чтобы купить их позже, потребуется оформить новый заказ.";
  $("confirm-submit").textContent = refund ? "Подтвердить возврат" : "Отменить заказ";
  return new Promise((resolve) => {
    const dialog = $("confirm-action");
    let confirmed = false;
    $("confirm-cancel").onclick = () => dialog.close();
    $("confirm-submit").onclick = () => { confirmed = true; dialog.close(); };
    dialog.addEventListener("close", () => resolve(confirmed), { once: true });
    openProductDialog(dialog);
  });
}
$("event-details").querySelector(".dialog-close").onclick = () => $("event-details").close();
function quantityControl(input) {
  const control = node("div", undefined, "quantity-control");
  const adjust = (delta) => {
    const value = Number(input.value) || 1;
    input.value = Math.min(Number(input.max), Math.max(1, value + delta));
    if (Number(input.value) !== value)
      motion(input, [{ opacity: .65 }, { opacity: 1 }], { duration: 240 });
  };
  for (const [label, delta] of [["−", -1], ["+", 1]]) {
    const step = node("button", label, "qty-step");
    step.type = "button";
    step.setAttribute("aria-label", (delta < 0 ? "Уменьшить" : "Увеличить") + " количество билетов");
    step.onclick = () => adjust(delta);
    control.append(step);
    if (delta < 0) control.append(input);
  }
  return control;
}
async function goToCatalog() {
  view = "catalog";
  await load();
}
function resetFilters() {
  for (const id of ["search", "city", "category"]) $(id).value = "";
}
async function mutate(path, method = "POST", body) {
  await api(path, method, body);
  await load();
}
function orderDetails(parent, order) {
  parent.replaceChildren();
  const composition = node("div", undefined, "order-composition");
  if ((order.items || []).length) composition.append(node("h4", "Состав заказа"));
  for (const item of order.items || [])
    composition.append(
      node(
        "p",
        (item.title || item.offer_id) +
          " × " +
          item.quantity +
          " · " +
          money(item.total_cents),
      ),
    );
  if (composition.children.length) parent.append(composition);
  const grid = node("div", undefined, "ticket-grid");
  for (const [index, ticket] of (order.tickets || []).entries()) {
    const box = node("div", undefined, "ticket");
    box.dataset.state = refundPending(order) ? "PAUSED" : ticket.status;
    const item = (order.items || []).find((item) => item.offer_id === ticket.offer_id);
    const name = String(item?.title || "").toLocaleLowerCase("ru");
    box.dataset.theme = /планет|звёзд|космос/.test(name) ? "space" : /глин|мастер|керами/.test(name) ? "craft" : "city";
    const heading = node("div", undefined, "ticket-heading");
    const graphic = node("span", undefined, "ticket-glyph");
    graphic.setAttribute("aria-hidden", "true");
    heading.append(graphic, node("span", "БИЛЕТ " + String(index + 1).padStart(2, "0") + " / " + String(order.tickets.length).padStart(2, "0"), "ticket-index"));
    box.append(heading);
    if (item) box.append(node("strong", item.title || "Билет на событие", "ticket-title"));
    box.append(node("div", "Билет · " + (refundPending(order) ? "Использование приостановлено" : statusText(ticket.status))));
    if (item) box.append(eventDetailsButton(item, "orders", "ticket-event-button"));
    if (order.status === "PAID" && ticket.status === "VALID" && !refundPending(order)) {
      box.append(node("code", ticket.code), button("Скопировать код", async () => {
          await navigator.clipboard.writeText(ticket.code);
          $("result").textContent = "Код билета скопирован";
        }));
      box.append(node("p", "Покажите этот код организатору на входе. Билет действует для одного прохода.", "muted"));
    }
    grid.append(box);
  }
  if (grid.children.length) {
    parent.append(node("h4", "Билеты · " + grid.children.length, "tickets-heading"), grid);
  }
  if (!(order.tickets || []).length)
    parent.append(node("p", "Билеты появятся после успешной оплаты.", "muted"));
}
function showOrderDetails(parent, order) {
  parent.querySelectorAll(":scope > .ticket").forEach((ticket) => ticket.remove());
  let box = parent.querySelector(".order-details");
  if (!box) {
    box = node("div", undefined, "order-details");
    parent.append(box);
  }
  orderDetails(box, order);
  return box;
}
function paymentScenario() {
  const scenario = node("select");
  scenario.setAttribute("aria-label", "Сценарий оплаты");
  for (const [value, label] of [
    ["success", "Успех"],
    ["error", "Ошибка"],
    ["delay", "Задержка"],
    ["timeout", "Таймаут"],
  ]) {
    const option = node("option", label);
    option.value = value;
    scenario.append(option);
  }
  return scenario;
}
async function payOrder(id, scenario) {
  let paid;
  try {
    paid = await api("orders/" + idpath(id) + "/pay", "POST", { scenario });
  } catch (error) {
    await load();
    throw error;
  }
  await load(paid.order);
}
function bankLink(value) {
  if (typeof value !== "string" || value.length > 2048 || !value.startsWith("https://ecomtest.sberbank.ru/pp/pay_ru?") || /[\u0000-\u0020\u007f]/.test(value)) return false;
  try {
    const url = new URL(value), entries = [...url.searchParams];
    return url.pathname === "/pp/pay_ru" && !url.hash && entries.length === 1 && entries[0][0] === "orderId" && /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/.test(entries[0][1]) && entries[0][1] !== "00000000-0000-0000-0000-000000000000";
  } catch {
    return false;
  }
}
function refundPending(order) {
  return ["PENDING", "UNKNOWN", "MANUAL_REVIEW"].includes(order.refund?.status);
}
function orderPayment(r, order) {
  const payment = order.payment || {};
  const bank = payment.provider === "sber" && payment.environment === "test";
  const active = order.status === "RESERVED";
  if (bank) {
    const messages = {
      NOT_STARTED: "Оплата на странице Сбера в тестовом контуре.",
      REGISTERING: "Создаём платёж. Обновите статус через минуту.",
      PENDING: active ? "Ожидаем подтверждение оплаты. После оплаты на странице Сбера обновите статус заказа." : "Результат платежа уточняется. Заказ закрыт, билеты не выпускаются.",
      SUCCEEDED: "Оплата подтверждена.",
      DECLINED: active && payment.final !== true && payment.form_url ? "Платёж отклонён. Если ссылка ещё доступна, можно продолжить оплату на странице Сбера." : "Платёж отклонён.",
      CANCELLED: "Платёж отменён.",
      REFUNDED: "Платёж возвращён.",
      UNKNOWN: "Результат платежа уточняется. Новая оплата недоступна до завершения проверки.",
      MANUAL_REVIEW: "Платёж требует проверки оператором. Обновите статус заказа позже.",
    };
    r.info.append(node("p", messages[payment.status] || "Результат оплаты пока не подтверждён.", "muted"));
    if (order.status === "EXPIRED")
      r.info.append(node("p", "Резерв истёк. Билеты по этому заказу не выпускаются; результат отмены или возврата указан ниже.", "muted"));
  }
  if (order.refund) {
    const messages = {
      PENDING: "Возврат обрабатывается. Использование билетов временно заблокировано.",
      UNKNOWN: "Результат возврата уточняется. Использование билетов временно заблокировано.",
      REFUNDED: "Полный возврат подтверждён.",
      CANCELLED: "Отмена без списания подтверждена.",
      DECLINED: "Возврат отклонён. Обновите статус заказа.",
      MANUAL_REVIEW: "Возврат требует проверки оператором. Использование билетов временно заблокировано.",
    };
    r.info.append(node("p", messages[order.refund.status] || "Результат возврата пока не подтверждён.", "muted"));
  }
  if (user?.role !== "customer") return;
  r.actions.append(button("Обновить статус", async () => {
    const data = await api("orders/" + idpath(order.id));
    await load(data.order);
  }));
  if (order.status !== "RESERVED" || refundPending(order)) return;
  if (bank) {
    if (payment.form_url && ["PENDING", "DECLINED"].includes(payment.status) && payment.final !== true && bankLink(payment.form_url)) {
      const link = node("a", payment.status === "DECLINED" ? "Продолжить оплату" : "Перейти на страницу Сбера");
      link.href = payment.form_url;
      link.rel = "noreferrer noopener";
      link.referrerPolicy = "no-referrer";
      r.actions.append(link);
    } else if (payment.form_url) {
      r.info.append(node("p", "Ссылка на оплату недоступна. Обновите статус заказа.", "error"));
    }
    if (payment.status === "NOT_STARTED" || payment.final === true && ["DECLINED", "CANCELLED"].includes(payment.status) && !order.refund)
      r.actions.append(button("Оплатить на странице Сбера", () => payOrder(order.id)));
  } else if (payment.provider === "mock" && payment.environment === "local") {
    r.info.append(node("p", "Тестовая оплата: деньги не списываются, данные карты не нужны.", "muted"));
    const scenario = paymentScenario();
    r.actions.append(scenario, button("Оплатить тестово", () => payOrder(order.id, scenario.value)));
  } else {
    r.info.append(node("p", "Оплата недоступна. Обновите статус заказа.", "error"));
  }
}
function permittedViews() {
  return !user
    ? ["catalog"]
    : user.role === "customer"
      ? ["catalog", "cart", "orders"]
      : user.role === "vendor"
        ? ["catalog", "applications", "offers", "sales"]
        : ["catalog", "applications", "offers", "orders", "sales", "admin"];
}
async function load(openOrder) {
  const permitted = permittedViews();
  if (!permitted.includes(view)) view = permitted[0];
  document
    .querySelectorAll("[data-view]")
    .forEach((b) => (b.hidden = !permitted.includes(b.dataset.view)));
  $("title").textContent = {
    catalog: "Каталог",
    cart: "Корзина",
    orders: "Заказы и билеты",
    applications: "Заявки на события",
    offers: "Мои события",
    sales: "Продажи",
    admin: "Панель администратора",
  }[view];
  $("hero").hidden = view !== "catalog";
  $("catalog-tools").hidden = view !== "catalog";
  $("section-eyebrow").textContent = view === "catalog" ? "НАХОДИТЕ СВОЁ" : "ЛИЧНЫЙ КАБИНЕТ";
  $("view-description").textContent = {
    catalog: "События, ради которых стоит отложить дела.",
    cart: "Почти готово. Ваши новые впечатления — в одном шаге.",
    orders: "Все ваши планы, статусы заказов и билеты в одном месте.",
    applications: "От хорошей идеи до события на карте города.",
    offers: "Наполните карточки событий и откройте продажи.",
    sales: "Результаты ваших событий и проверка билетов на входе.",
    admin: "Заявки вендоров и контроль каталога.",
  }[view];
  document.title = $("title").textContent + " · НетДосуга";
  document
    .querySelectorAll("[data-view]")
    .forEach((b) => {
      b.classList.toggle("active", b.dataset.view === view);
      if (b.dataset.view === view) b.setAttribute("aria-current", "page");
      else b.removeAttribute("aria-current");
    });
  document.querySelectorAll("[data-category]").forEach((b) => {
    const active = b.dataset.category === $("category").value;
    b.classList.toggle("active", active);
    b.setAttribute("aria-pressed", String(active));
  });
  $("filter-reset").hidden = !["search", "city", "category"].some((id) => $(id).value);
  $("filters").hidden = view !== "catalog";
  $("application").hidden = view !== "applications" || user?.role !== "vendor";
  $("redemption").hidden = view !== "sales" || user?.role !== "vendor";
  const query =
    view === "catalog"
      ? "?" +
        new URLSearchParams({
          city: $("city").value,
          category: $("category").value,
        })
      : "";
  $("content").className = view;
  $("catalog-summary").textContent = "";
  loadingState();
  if (view === "admin") {
    try {
      await renderAdmin();
    } catch (error) {
      $("content").replaceChildren();
      emptyState("Не удалось загрузить раздел", "Проверьте соединение и попробуйте ещё раз.", load, "Попробовать снова");
      throw error;
    } finally {
      $("content").setAttribute("aria-busy", "false");
    }
    return;
  }
  let data;
  try {
    const [payload, cart] = await Promise.all([
      api(view + query),
      user?.role === "customer" && cartQuantity === null && view !== "cart"
        ? fetch("/api/v1/shop/cart", { signal: AbortSignal.timeout(3000) }).then((res) => res.ok ? res.json() : null).catch(() => null)
        : null,
    ]);
    data = payload;
    if (cart?.cart) updateCartCount(cart.cart);
    if (data.cart) updateCartCount(data.cart);
  } catch (error) {
    $("content").replaceChildren();
    $("catalog-summary").textContent = "";
    emptyState("Не удалось загрузить раздел", "Проверьте соединение и попробуйте ещё раз.", load, "Попробовать снова");
    throw error;
  } finally {
    $("content").setAttribute("aria-busy", "false");
  }
  $("content").replaceChildren();
  if (view === "catalog") {
    const search = $("search").value.trim().toLocaleLowerCase("ru");
    const offers = (data.offers || []).filter((offer) => !search || [offer.title, offer.description, offer.city, offer.category, offer.schedule].join(" ").toLocaleLowerCase("ru").includes(search));
    $("catalog-summary").textContent = offers.length ? "Событий: " + offers.length : "";
    for (const offer of offers) {
      const r = row(
        offer.title,
        offer.city + " · " + offer.category,
      );
      r.row.prepend(eventImage({ ...offer, image_url: offer.image_url || offer.photo_path }));
      r.info.className = "event-body";
      r.info.querySelector(".muted").className = "event-meta";
      r.info.prepend(r.info.querySelector(".event-meta"));
      const bottom = node("div", undefined, "event-bottom");
      bottom.append(node("div", money(offer.price_cents), "price"), node("span", Number(offer.available) > 0 ? "В продаже" : "Билетов нет", "availability"));
      r.info.append(
        node("p", offer.description, "event-description"), bottom,
      );
      r.info.append(r.actions);
      const qty = node("input");
      qty.type = "number";
      qty.required = true;
      qty.min = 1;
      qty.max = Math.min(20, Number(offer.available || 0));
      qty.value = 1;
      qty.inputMode = "numeric";
      qty.setAttribute("aria-label", "Количество для " + offer.title);
      const facts = node("p", undefined, "event-facts");
      facts.append(node("span", eventDate(offer.starts_at), "event-when"), node("span", offer.venue || "Площадка уточняется", "event-venue"));
      r.info.insertBefore(facts, bottom);
      if (offer.schedule) r.info.insertBefore(node("p", "Расписание: " + offer.schedule, "muted"), bottom);
      const detail = button("О событии", () => showEvent({ ...offer, image_url: offer.image_url || offer.photo_path }, qty));
      detail.className = "event-detail-button";
      r.info.insertBefore(detail, bottom);
      if (user && user.role !== "customer") {
        r.actions.append(
          node("p", "Для покупки войдите как покупатель.", "muted"),
        );
        continue;
      }
      if (Number(offer.available) <= 0) {
        r.actions.append(node("p", "Все билеты разобрали", "muted"));
        continue;
      }
      let feedbackTimer;
      const addButton = button(user ? "В корзину" : "Войти и купить", async () => {
          if (!qty.reportValidity()) return;
          if (user) {
            const quantity = Number(qty.value);
            clearTimeout(feedbackTimer);
            const loadingTimer = setTimeout(() => {
              addButton.dataset.state = "loading";
              addButton.textContent = "Добавляем…";
            }, 200);
            addButton.setAttribute("aria-busy", "true");
            try {
              const data = await api("cart/items", "POST", {
                offer_id: offer.id,
                quantity,
              }, undefined, false);
              clearTimeout(loadingTimer);
              updateCartCount(data.cart);
              addButton.dataset.state = "added";
              addButton.textContent = "Добавлено";
              const check = node("span", "✓");
              check.setAttribute("aria-hidden", "true");
              addButton.prepend(check);
              motion(addButton, [{ opacity: .8 }, { opacity: 1 }], { duration: 320 });
              showCartToast(offer.title, quantity);
              if ($("result").classList.contains("error")) {
                $("result").textContent = "Билеты добавлены в корзину.";
                $("result").className = "success";
              }
            } finally {
              clearTimeout(loadingTimer);
              addButton.removeAttribute("aria-busy");
              if (addButton.dataset.state === "loading") {
                delete addButton.dataset.state;
                addButton.textContent = "В корзину";
              } else feedbackTimer = setTimeout(() => {
                if (addButton.dataset.state === "added") {
                  delete addButton.dataset.state;
                  addButton.textContent = "В корзину";
                  motion(addButton, [{ opacity: .8 }, { opacity: 1 }], { duration: 320 });
                }
              }, 2200);
            }
          } else showAuth();
        });
      r.actions.append(quantityControl(qty), addButton);
    }
    if (!offers.length) emptyState(
      "Пока ничего не нашлось",
      "Попробуйте другой город, категорию или название. Новые планы обязательно найдутся.",
      async () => { resetFilters(); await load(); }, "Сбросить фильтры",
    );
  }
  if (view === "cart") {
    const cart = data.cart || {};
    for (const item of cart.items || []) {
      const r = row(
        item.title || item.offer_id,
        "Количество: " + item.quantity + " · " + money(item.total_cents),
      );
      r.info.append(eventDetailsButton(item, "cart", "cart-detail-button"));
      const form = node("form", undefined, "cart-quantity-form");
      const label = node("label", "Количество билетов"), quantity = node("input");
      quantity.type = "number"; quantity.min = 1; quantity.max = Math.min(20, Number(item.available || 20));
      quantity.required = true; quantity.value = item.quantity;
      label.append(quantity);
      const save = node("button", "Обновить количество");
      form.append(label, save);
      form.onsubmit = (event) => {
        event.preventDefault();
        run(async () => {
          await api("cart/items", "POST", { offer_id: item.offer_id, quantity: Number(quantity.value) });
          await load();
        });
      };
      r.info.append(form);
      r.actions.append(
        button("Убрать", async () => {
          const data = await api("cart/items/" + idpath(item.offer_id), "DELETE");
          updateCartCount(data.cart);
          const animation = motion(r.row, [{ opacity: 1 }, { opacity: 0 }], { duration: 300 });
          await animation?.finished.catch(() => {});
          await load();
        }),
      );
    }
    if ((cart.items || []).length) {
      const summary = node("section", undefined, "checkout-summary");
      summary.append(node("h2", "Ваш следующий выход в город"), node("p", "Итого: " + money(cart.total_cents), "price"), node("p", "После оформления места будут зарезервированы на 15 минут.", "muted"));
      $("content").append(summary);
      const mock = data.payment_mode === "mock";
      const bank = data.payment_mode === "sber-test";
      if (!mock && !bank) {
        $("content").append(node("p", "Оплата временно недоступна. Обновите страницу позже.", "error"));
        return;
      }
      const scenario = mock ? paymentScenario() : null;
      const actions = node("div", undefined, "actions");
      if (scenario) actions.append(scenario);
      actions.append(
        button(mock ? "Оплатить тестово" : "Оплатить на странице Сбера", async () => {
          const actor = user.id;
          const selectedScenario = scenario?.value;
          checkoutKeys[actor] ??= crypto.randomUUID();
          const { order } = await api("orders", "POST", {}, checkoutKeys[actor]);
          // A replayed checkout may preserve a newer cart. Read its real count.
          cartQuantity = null;
          delete checkoutKeys[actor];
          view = "orders";
          await payOrder(order.id, selectedScenario);
        }),
      );
      summary.append(
        node("p", mock ? "Тестовая оплата: деньги не списываются, данные карты не нужны." : "Оплата на странице Сбера в тестовом контуре. Реквизиты карты вводятся на стороне банка.", "muted"),
        actions,
      );
    }
  }
  if (view === "orders") {
    for (const order of data.orders || []) {
      const r = row(
        "Заказ от " + new Date(order.created_at).toLocaleDateString("ru-RU"),
        statusText(order.status) +
          " · " +
          money(order.total_cents) +
          (order.expires_at && order.status === "RESERVED"
            ? " · резерв до " +
              new Date(order.expires_at).toLocaleTimeString("ru-RU", {
                hour: "2-digit",
                minute: "2-digit",
              })
            : ""),
      );
      statusBadge(r.info, order.status);
      r.row.classList.add("order-card");
      r.info.classList.add("order-main");
      r.actions.classList.add("order-actions");
      const label = node("p", "ЗАКАЗ / " + String(order.id).slice(0, 8).toLocaleUpperCase("ru"), "order-reference");
      r.info.prepend(label);
      const summary = r.info.querySelector(".muted");
      summary.textContent = order.expires_at && order.status === "RESERVED"
        ? "Резерв до " + new Date(order.expires_at).toLocaleTimeString("ru-RU", { hour: "2-digit", minute: "2-digit" }) : "";
      const total = node("div", undefined, "order-total");
      total.append(node("span", "Сумма заказа"), node("strong", money(order.total_cents)));
      r.actions.append(total);
      if (order.status === "PAID") r.row.classList.add("paid-order");
      for (const item of order.items || [])
        r.info.append(
          node(
            "div",
            (item.title || item.offer_id) +
              " × " +
              item.quantity +
              " · " +
              money(item.total_cents),
            "order-item-summary",
          ),
        );
      for (const ticket of order.tickets || []) {
        r.info.append(
          node("div", "Билет · " + statusText(ticket.status), "ticket"),
        );
      }
      const detailsButton = button("Подробнее", async () => {
          const expanded = r.info.querySelector(".order-details");
          if (expanded) {
            expanded.remove();
            detailsButton.textContent = "Подробнее";
            detailsButton.setAttribute("aria-expanded", "false");
            detailsButton.removeAttribute("aria-controls");
            const bounds = detailsButton.getBoundingClientRect();
            if (bounds.top < 0 || bounds.bottom > window.innerHeight)
              detailsButton.scrollIntoView({ block: "nearest", behavior: "instant" });
            return;
          }
          const d = await api("orders/" + idpath(order.id));
          expandDetails(d.order);
        });
      detailsButton.className = "order-main-action";
      detailsButton.setAttribute("aria-expanded", "false");
      function expandDetails(detail) {
        const box = showOrderDetails(r.info, detail);
        box.id = "order-details-" + order.id;
        detailsButton.textContent = "Свернуть";
        detailsButton.setAttribute("aria-expanded", "true");
        detailsButton.setAttribute("aria-controls", box.id);
      }
      r.actions.append(detailsButton);
      if (order.id === openOrder?.id)
        expandDetails(openOrder);
      orderPayment(r, order);
      if (user?.role === "customer" && !refundPending(order) && !["CANCELLED", "REFUNDED", "EXPIRED"].includes(order.status))
        r.actions.append(
          button("Отменить / вернуть", async () => {
            if (await confirmCancellation(order)) await mutate("orders/" + idpath(order.id) + "/cancel");
          }),
        );
    }
  }
  if (view === "applications") {
    for (const app of data.applications || []) {
      const r = row(
        app.title,
        app.organization +
          " · " +
          app.city +
          " · " +
          app.category +
          " · " +
          statusText(app.status),
      );
      statusBadge(r.info, app.status);
      r.info.append(
        node("p", "ИНН: " + (app.inn || "—") + " · ОГРН: " + (app.ogrn || "—")),
        node("p", "Адрес: " + (app.address || "—")),
        node("p", "Контакт: " + (app.contact_person || "—")),
        node("p", "БИК: " + (app.bik || "—") + " · Счёт: " + (app.account || "—")),
      );
      if (app.reason) r.info.append(node("p", app.reason, "muted"));
      if (user?.role === "admin" && app.status === "PENDING") {
        r.actions.append(
          button("Одобрить", () =>
            mutate("applications/" + idpath(app.id) + "/approve"),
          ),
          button("Отклонить", async () => {
            const form = node("form"),
              input = node("input"),
              send = node("button", "Подтвердить отказ");
            input.required = true;
            input.placeholder = "Причина отклонения";
            input.setAttribute("aria-label", "Причина отклонения");
            form.append(input, send);
            form.onsubmit = (e) => {
              e.preventDefault();
              run(() =>
                mutate("applications/" + idpath(app.id) + "/reject", "POST", {
                  reason: input.value,
                }),
              );
            };
            r.info.append(form);
            input.focus();
          }),
        );
      }
    }
  }
  if (view === "offers") {
    for (const offer of data.offers || []) {
      const r = row(
        offer.title,
        statusText(offer.status) +
          " · " +
          money(offer.price_cents) +
          " · доступно " +
          offer.available +
          " / " +
          offer.capacity,
      );
      statusBadge(r.info, offer.status);
      if (user?.role !== "vendor" && user?.role !== "admin") continue;
      const form = node("form", undefined, "edit");
      for (const [name, label, type] of [
        ["title", "Название", "text"],
        ["description", "Описание", "text"],
        ["city", "Город", "text"],
        ["category", "Категория", "text"],
        ["schedule", "Расписание", "text"],
        ["price_cents", "Цена, ₽", "number"],
        ["capacity", "Количество мест", "number"],
      ]) {
        const l = node("label", label),
          input = node(name === "description" ? "textarea" : "input");
        input.name = name;
        if (name !== "description") input.type = type;
        else input.rows = 3;
        input.value =
          name === "price_cents"
            ? Number(offer[name] || 0) / 100
            : (offer[name] ?? "");
        if (name === "price_cents") input.step = "0.01";
        input.required = name !== "schedule";
        if (type === "number") {
          input.min = name === "price_cents" ? "0.01" : String(Math.max(0, Number(offer.capacity || 0) - Number(offer.available || 0)));
          input.max = name === "price_cents" ? "1000000" : "100000";
        }
        if (type === "text") input.maxLength = 300;
        l.append(input);
        form.append(l);
      }
      for (const [name, label, type] of [["starts_at", "Дата и время (ваш часовой пояс)", "datetime-local"], ["venue", "Площадка", "text"], ["address", "Адрес", "text"], ["image_url", "Фото — HTTPS-ссылка", "url"]]) {
        const field = node("label", label + " · необязательно"), input = node("input");
        input.name = name; input.type = type; input.maxLength = name === "image_url" ? 2048 : 300;
        if (name === "starts_at" && offer[name]) {
          const date = new Date(offer[name]);
          if (Number.isFinite(date.getTime())) input.value = new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
        } else input.value = offer[name] || "";
        if (name === "image_url") input.placeholder = "https://…";
        field.append(input); form.append(field);
      }
      // Presentation only: retain the same inputs and native FormData contract.
      for (const [heading, names] of [
        ["Основное", ["title", "category", "description"]],
        ["Место и время", ["starts_at", "schedule", "city", "venue", "address"]],
        ["Билеты", ["price_cents", "capacity"]],
        ["Фотография", ["image_url"]],
      ]) {
        const group = node("fieldset", undefined, "form-group");
        group.append(node("legend", heading));
        for (const name of names) group.append(form.querySelector('[name="' + name + '"]').closest("label"));
        form.append(group);
      }
      const save = node("button", "Сохранить");
      save.className = "primary";
      form.append(save);
      form.onsubmit = (e) => {
        e.preventDefault();
        run(async () => {
          const values = Object.fromEntries(new FormData(form));
          values.price_cents = Math.round(Number(values.price_cents) * 100);
          values.capacity = Number(values.capacity);
          values.starts_at = values.starts_at ? new Date(values.starts_at).toISOString() : "";
          await mutate("offers/" + idpath(offer.id), "PATCH", values);
        });
      };
      r.info.append(form);
      r.actions.append(
        button("Опубликовать", () =>
          mutate("offers/" + idpath(offer.id) + "/publish"),
        ),
      );
      const photo = node("input");
      photo.type = "file";
      photo.accept = "image/jpeg,image/png";
      photo.setAttribute("aria-label", "Фото для " + offer.title);
      r.info.append(photo);
      r.actions.append(
        button("Загрузить фото", () => uploadOfferPhoto(offer.id, photo)),
      );
      if (offer.status === "PUBLISHED" && user?.role === "admin")
        r.actions.append(
          button("Снять с продажи", () =>
            mutate("offers/" + idpath(offer.id) + "/unpublish"),
          ),
        );
    }
  }
  if (view === "sales") {
    const stats = node("div", undefined, "sales-summary");
    for (const [title, value] of [["Выручка", data.gross_cents], ["Комиссия сервиса", data.commission_cents], ["Вам к выплате", data.net_cents]]) {
      const stat = node("div", undefined, "stat-card");
      stat.append(node("span", title, "muted"), node("strong", money(value)));
      stats.append(stat);
    }
    $("content").append(stats);
    for (const sale of data.sales || []) {
      row(
        sale.title || sale.order_id || sale.offer_id,
        "Выручка: " +
          money(sale.gross_cents ?? sale.total_cents) +
          " · комиссия: " +
          money(sale.commission_cents),
      );
    }
    $("content").append(
      node(
        "p",
        "Выручка " +
          money(data.gross_cents) +
          " · комиссия " +
          money(data.commission_cents) +
          " · вендору " +
          money(data.net_cents),
        "price sr-only",
      ),
    );
  }
  if (view === "cart" && !(data.cart?.items || []).length)
    emptyState("В корзине пока нет билетов", "Выберите событие в афише — хорошие планы начинаются с первого билета.", goToCatalog);
  if (!$("content").children.length)
    emptyState(
      view === "orders" ? "Ваши планы ещё впереди" : "Здесь пока нет записей",
      view === "orders" ? "Найдите событие по душе. После покупки билеты появятся здесь." : "Новые записи появятся здесь после первого действия.",
      view === "orders" ? goToCatalog : undefined,
    );
}
document.querySelectorAll("[data-view]").forEach(
  (b) =>
    (b.onclick = () =>
      run(async () => {
        if (view !== b.dataset.view) {
          $("result").textContent = "";
          $("result").className = "";
        }
        view = b.dataset.view;
        await load();
      })),
);
$("refresh").onclick = () => run(load);
$("filters").onsubmit = (e) => { e.preventDefault(); run(load); };
$("filter-reset").onclick = () => run(async () => { resetFilters(); await load(); });
document.querySelectorAll("[data-category]").forEach((b) => {
  b.onclick = () => run(async () => { $("category").value = b.dataset.category; await load(); });
});
$("application").onsubmit = (e) => {
  e.preventDefault();
  run(() =>
    mutate("applications", "POST", Object.fromEntries(new FormData(e.target))),
  );
};
$("redeem").onsubmit = (e) => {
  e.preventDefault();
  run(() =>
    mutate("tickets/" + idpath(new FormData(e.target).get("code")) + "/redeem"),
  );
};
run(async () => {
  try {
    const r = await fetch("/api/v1/auth/session", { signal: AbortSignal.timeout(8000) });
    if (r.ok) user = (await r.json()).user;
  } catch {}
  renderAccount();
  if (paymentReturn && user?.role === "customer") view = "orders";
  await load();
  if (paymentReturn && !user) {
    showAuth();
    $("result").textContent = "Войдите в аккаунт, чтобы проверить результат оплаты в «Моих билетах».";
  }
});

function statusText(status) {
  return (
    {
      RESERVED: "Ожидает оплаты",
      PAID: "Оплачен",
      CANCELLED: "Отменён",
      REFUNDED: "Возвращён",
      EXPIRED: "Резерв истёк",
      PENDING: "На проверке",
      APPROVED: "Одобрено",
      REJECTED: "Отклонено",
      DRAFT: "Черновик",
      PUBLISHED: "В продаже",
      ACTIVE: "Действует",
      ISSUED: "Действует",
      VALID: "Действителен",
      REDEEMED: "Использован",
      REVOKED: "Аннулирован",
    }[status] || status
  );
}
function showAuth() {
  authOpener = lastInteraction;
  $("auth-result").hidden = true;
  if (!$("auth").open) $("auth").showModal();
  motion($("auth"), [{ opacity: 0, transform: "translateY(6px)" }, { opacity: 1, transform: "translateY(0)" }], { duration: 360 });
  $("auth-form").elements.email.focus();
}
function renderAccount() {
  $("account").replaceChildren();
  if (user) {
    const identity = node("div", undefined, "account-identity");
    const avatar = node("span", (user.name || "Г").slice(0, 1).toLocaleUpperCase("ru"), "account-avatar");
    avatar.setAttribute("aria-hidden", "true");
    const details = node("span", undefined, "account-details");
    details.append(node("strong", user.name), node("small", { customer: "Покупатель", vendor: "Организатор", admin: "Модератор" }[user.role]));
    identity.append(avatar, details);
    $("account").append(
      identity,
      button("Выйти", async () => {
        await api("auth/logout", "POST", {});
        user = null;
        updateCartCount(null);
        hideCartToast();
        view = "catalog";
        renderAccount();
        await load();
      }),
    );
  } else $("account").append(button("Войти", showAuth));
}
$("auth-close").onclick = () => {
  $("auth").close();
};
$("auth").addEventListener("close", () => {
  $("auth-form").elements.password.value = "";
  requestAnimationFrame(() => {
    const target = authOpener?.isConnected ? authOpener : $("account").querySelector("button");
    if (target && !target.disabled) target.focus();
  });
});
$("auth").addEventListener("click", (event) => {
  if (event.target !== $("auth")) return;
  const bounds = $("auth").getBoundingClientRect();
  if (event.clientX < bounds.left || event.clientX > bounds.right || event.clientY < bounds.top || event.clientY > bounds.bottom) $("auth").close();
});
$("auth-toggle").onclick = () => {
  registering = !registering;
  $("name-field").hidden = !registering;
  $("role-field").hidden = !registering;
  $("auth-result").hidden = true;
  $("auth-title").textContent = registering ? "Начнём с знакомства" : "С возвращением";
  $("auth-description").textContent = registering ? "Создайте аккаунт для ваших будущих впечатлений." : "Войдите, чтобы сохранить планы и купить билеты.";
  $("auth-submit").textContent = registering ? "Зарегистрироваться" : "Войти";
  $("auth-toggle").textContent = registering
    ? "У меня есть аккаунт"
    : "Создать аккаунт";
  $("auth-form").elements.name.required = registering;
  $("auth-form").elements.password.autocomplete = registering ? "new-password" : "current-password";
  $("auth-form").elements[registering ? "name" : "email"].focus();
};
$("auth-form").onsubmit = (e) => {
  e.preventDefault();
  run(async () => {
    const values = Object.fromEntries(new FormData(e.target));
    if (!registering) {
      delete values.name;
      delete values.role;
    }
    const data = await api(
      "auth/" + (registering ? "register" : "login"),
      "POST",
      values,
    );
    user = data.user;
    e.target.reset();
    $("auth").close();
    renderAccount();
    view =
      user.role === "vendor"
        ? "offers"
        : user.role === "admin"
          ? "applications"
          : paymentReturn ? "orders" : "catalog";
    await load();
  });
};
$("cart-toast-open").onclick = async () => {
  await run(async () => {
    await hideCartToast();
    view = "cart";
    await load();
  });
  document.querySelector('nav [data-view="cart"]').focus({ preventScroll: true });
};
$("cart-toast-close").onclick = hideCartToast;
$("cart-toast").addEventListener("pointerenter", () => clearTimeout(toastTimer));
$("cart-toast").addEventListener("pointerleave", scheduleToastDismiss);
$("cart-toast").addEventListener("focusin", () => clearTimeout(toastTimer));
$("cart-toast").addEventListener("focusout", scheduleToastDismiss);
new MutationObserver(() => {
  if ($("result").textContent)
    motion($("result"), [{ opacity: .7 }, { opacity: 1 }], { duration: 320 });
}).observe($("result"), { childList: true, characterData: true, subtree: true });
