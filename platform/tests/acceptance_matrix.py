"""Map acceptance IDs to assertions, source and evidence without treating skipped work as covered."""

import argparse
from collections import Counter
import json
import re
from pathlib import Path

import acceptance_browser
import acceptance_faults
import acceptance_load
import acceptance_negative
import acceptance_observe
from acceptance_cases import cases
from acceptance_run import GO_MODULES, source_hash


# Assertion descriptions apply to each parameterized variant. Each variant is
# counted independently, including variants with missing evidence.
RULES = {
    "S-01": ("P0", "platform/compose.ha.yaml", "Все readiness, проверка primary и чтение контрольной записи"),
    "S-02": ("P1", "gateway/web/app.js", "В UI и API одна и та же цена, DRAFT скрыт"),
    "S-03": ("P0", "identity-service/main.go", "Cookie отозвана, повторный запрос возвращает 401"),
    "S-04": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Сумма, комиссия, единственный билет и эффект у провайдера"),
    "S-05": ("P1", "notification-service/business.go", "Уведомление по event_id, trace_id совпадает"),
    "S-06": ("P1", "gateway/swagger.go", "Выполнение запроса через Swagger, 8 targets UP, рост счётчика и данные панели"),
    "F-01": ("P0", "identity-service/main.go", "Роль и нормализованная почта, bcrypt и подтверждение входом"),
    "F-02": ("P0", "gateway/auth.go", "Общая сессия реплик, cookie HttpOnly/Lax, хэш и срок 24 часа"),
    "F-03": ("P1", "order-service/business.go", "PENDING с полями и владельцем, заявка видна модератору"),
    "F-04": ("P1", "order-service/business.go", "APPROVED и один DRAFT того же владельца, черновик скрыт"),
    "F-05": ("P1", "order-service/business.go", "REJECTED и точная причина, черновик отсутствует"),
    "F-06": ("P1", "order-service/business.go", "PUBLISHED, точные поля и остаток в каталоге"),
    "F-07": ("P1", "order-service/business.go", "Точные множества фикстур по фильтрам, лимит и порядок по ID"),
    "F-08": ("P0", "order-service/business.go", "Одна строка, точная сумма, замена или удаление количества"),
    "F-09": ("P0", "order-service/business.go", "390000 и 39000, A×2/B×1, остаток 0/1, пустая корзина и +15 мин"),
    "F-10": ("P0", "order-service/business.go", "Повтор возвращает тот же заказ без резерва и события"),
    "F-10-changed-cart": ("P0", "order-service/business.go", "Повтор со старым ключом возвращает исходный заказ, сохраняет новую корзину и остатки"),
    "F-11": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "RESERVED→PAID, A/A/B VALID, один платёж и одно событие"),
    "F-12": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Повторная оплата возвращает прежние платёж и билеты"),
    "F-13": ("P0", "order-service/business.go", "Список и детали ограничены заказами покупателя"),
    "F-14": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "RESERVED→CANCELLED, места освобождены без списания"),
    "F-15": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "PAID→CANCELLED, VALID→REVOKED, один возврат на 390000"),
    "F-16": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Повтор отмены сохраняет эффект, остатки и события"),
    "F-17": ("P0", "order-service/payment_expiry.go", "Просроченный и будущий резерв, идемпотентное истечение"),
    "F-18": ("P0", "order-service/business.go", "VALID→REDEEMED ровно для одного билета"),
    "F-19": ("P0", "order-service/business.go", "Продажи по владельцу и карточке, количество билетов, gross/commission/net; отмена исключена"),
    "F-20": ("P1", "notification-service/business.go", "Тип, order_id, event_id, одна доставка и сквозной trace"),
    "N-01a": ("P0", "identity-service/main.go", "EMAIL_EXISTS и один пользователь для каждого варианта почты"),
    "N-01b": ("P0", "identity-service/main.go", "Одинаковый 401, без создания сессии"),
    "N-02a": ("P0", "gateway/auth.go", "Создание admin и подмена роли запрещены, сущности сохранены"),
    "N-02b": ("P0", "order-service/business.go", "403 и сохранность данных по всем маршрутам матрицы"),
    "N-03": ("P0", "gateway/auth.go", "401/403 для cookie и Origin, корзина и записи сессии сохранены"),
    "N-05a": ("P1", "order-service/business.go", "Не создана заявка без обязательного поля"),
    "N-05b": ("P1", "order-service/business.go", "Неполный черновик остаётся скрытым"),
    "N-05c": ("P1", "order-service/business.go", "Состояние заявки и количество черновиков сохранены"),
    "N-06a": ("P0", "order-service/business.go", "Целые границы цены приняты, неверные цены не записаны"),
    "N-06b": ("P0", "order-service/business.go", "Количество и сумма корзины, места не зарезервированы"),
    "N-06c": ("P0", "order-service/business.go", "Ниже занятых нельзя, остаток согласован с вместимостью"),
    "N-06d": ("P0", "gateway/shop.go", "4xx, корзина, заказы и остаток сохранены"),
    "N-06e": ("P0", "gateway/shop.go; order-service/business.go", "Точные дробные JSON literals и null capacity отвергнуты; корзина, предложение, цена, остаток и заказы неизменны"),
    "N-07a": ("P0", "order-service/business.go", "404 для несуществующей записи либо черновика"),
    "N-07b": ("P0", "order-service/business.go", "Запрет перехода, данные заказа и деньги сохранены"),
    "N-08": ("P0", "order-service/business.go", "Откат всего резерва при нехватке мест во второй позиции"),
    "N-09": ("P0", "order-service/business.go", "В конкуренции за последнее место ровно один победитель"),
    "N-10a": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Один ID, набор билетов и провайдерский эффект в гонке"),
    "N-10b": ("P0", "payment-mock/main.go", "409 при изменении суммы или заказа, прежний результат сохраняется"),
    "N-10c": ("P0", "order-service/payment_lifecycle.go; gateway/shop.go", "Подмена денег, результата, провайдера и return URL запрещена без изменения данных"),
    "N-11a": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "DECLINED/final без списания, бизнес-данные неизменны"),
    "N-11b": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Первый отказ возврата не оставляет блокировку погашения"),
    "N-11c": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Deadline оплаты, состояние заказа и деньги сохранены"),
    "N-12b-payment-rollback": ("P0", "order-service/payment_recovery.go; order-service/payment_lifecycle.go", "Отмена до выдачи после rollback PAID: 0 билетов, один полный возврат, освобождение мест и одно событие отмены"),
    "N-12b-auto-recovery": ("P0", "order-service/payment_recovery.go; order-service/payment_lifecycle.go", "После rollback PAID фоновая сверка без GET/POST сама выдаёт 3 разных VALID билета и одно событие; последующая отмена возвращает деньги один раз"),
    "N-13b": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Откат CANCELLED сохраняет блокировку, возврат не дублируется"),
    "N-15a": ("P0", "order-service/business.go", "Одно погашение и одно событие при конкуренции"),
    "N-15b": ("P0", "order-service/payment_lifecycle.go; order-service/payment_recovery.go; order-service/business.go", "Возврат со статусом REVOKED либо погашение без возврата"),
    "N-16": ("P0", "order-service/business.go", "Новая цена в каталоге, прежняя цена и сумма платежа"),
    "N-17": ("P0", "order-service/business.go", "Комиссии 19 и 10, суммарно 29, net 271"),
    "N-18a": ("P0", "notification-service/business.go", "Повторное событие создаёт один внешний эффект"),
    "N-18b": ("P1", "notification-service/business.go", "Poison привязан к позиции, следующее событие доставлено"),
    "N-19": ("P0", "order-service/business.go", "Резерв в БД при недоступном Kafka, последующее опустошение outbox"),
    "N-20a": ("P0", "order-service/business.go", "Прерывание после publish и повтор с одним уведомлением"),
    "N-20b": ("P0", "notification-service/business.go", "Прерывание после письма, один внешний эффект и сдвиг offset"),
    "N-22": ("P0", "gateway/web/app.js", "HTML остаётся текстом, браузер не создаёт элемент и не запрашивает src"),
    "E-01": ("P1", "gateway/web/app.js", "Заявка и модерация в кабинетах, публичная карточка после публикации"),
    "E-02": ("P0", "gateway/web/app.js", "Покупка через UI, 390000, A/A/B и одна доставка"),
    "E-02-NFR-8": ("P1", "gateway/web/app.js", "Число обязательных этапов покупки ≤4"),
    "E-03": ("P0", "gateway/web/app.js", "Возврат сохраняется после refresh, места и платёж сверены"),
    "E-04": ("P0", "gateway/web/app.js", "Повтор погашения запрещён, выручка сохраняется"),
    "E-05": ("P1", "gateway/web/app.js", "После отказа доступен повтор, успешный платёж один"),
    "E-06": ("P1", "gateway/web/style.css", "Ширины 360/390/1440, клавиатура, фокус, обязательное поле"),
    "UI": ("P2", "gateway/web/app.js", "Дополнительные ветки регистрации, отклонения заявки и пустой корзины"),
    "H-01": ("P0", "platform/ha/gateway.cfg", "Реплика отключена, повтор checkout возвращает один резерв"),
    "H-02": ("P0", "platform/scripts/ha-postgres.ps1", "Fencing и сохранённый заказ, запись после promotion"),
    "H-03a": ("P0", "platform/scripts/ha-postgres.ps1", "Rejoin, правильные роли, маркер дошёл на реплику"),
    "H-03b": ("P0", "platform/compose.ha.yaml", "Сессия, платежи и возврат переживают полный stop/up"),
    "H-04": ("P0", "platform/ha/postgres.sh", "Запуск на новых томах и повтор без дублей миграций"),
    "O-01": ("P1", "order-service/business.go", "HTTP/gRPC, SQL, Kafka, связи и параметры точной трассы"),
    "O-02": ("P1", "order-service/internal/observe/diagnostic.go", "Span ошибки, связанный лог, рост счётчика"),
    "O-03": ("P0", "gateway/telemetry.go", "Секреты отсутствуют в scoped traces/logs/metrics"),
    "L-01": ("P1", "platform/tests/acceptance_load.py", "99 API + 1 браузер, средние ≤2 с, проверка фильтров и реплик"),
    "L-02": ("P0", "platform/tests/acceptance_load.py", "20 пользователей, точная сверка заказов, билетов, эффектов, остатков и outbox"),
}

GO_RULES = {
    "N-04-register": ("P0", "identity-service/main.go", "Окно регистрации на IP", "identity-service", "TestN04RegistrationRateLimitPerIP"),
    "N-04-login": ("P0", "identity-service/main.go", "Окно входа на нормализованный email", "identity-service", "TestIdentityDatabase/N04_normalized_login_key_and_window"),
    "N-04-success": ("P0", "identity-service/main.go", "Успешный вход сбрасывает счётчик", "identity-service", "TestIdentityDatabase/N04_successful_login_resets_the_counter"),
    "N-12a": ("P0", "order-service/payment_expiry.go", "Неопределённая оплата компенсируется при истечении", "order-service", "TestBusinessDatabase/N12a_lost_payment_response_compensates_after_expiry"),
    "N-13a": ("P0", "order-service/payment_recovery.go; order-service/payment_lifecycle.go", "Потеря ответа и поздний отказ сохраняют блокировку погашения", "order-service", "TestBusinessDatabase/N13a_lost_refund_response_retains_redemption_fence"),
    "N-14a": ("P0", "order-service/payment_expiry.go", "Истечение во время HTTP освобождает места, позднее списание компенсируется", "order-service", "TestBusinessDatabase/N14a_expiry_during_provider_HTTP_releases_inventory_and_compensates"),
    "N-14b": ("P0", "order-service/payment_lifecycle.go", "Намерение отмены блокирует оплату до завершения отмены", "order-service", "TestBusinessDatabase/N14b_cancellation_intent_blocks_payment"),
    "N-21a-offline": ("P1", "gateway/shop.go", "Unavailable преобразуется в 502", "gateway", "TestShopErrors/offline"),
    "N-21a-deadline": ("P1", "gateway/shop.go", "Истечение deadline преобразуется в 504", "gateway", "TestN21ShopTransportDeadline"),
    "N-21b": ("P1", "gateway/shop.go", "Некорректный ответ каталога преобразуется в 502", "gateway", "TestShopErrors/bad_catalog_JSON"),
    "O-03-gateway-limits": ("P0", "gateway/telemetry.go", "Лимиты количества, глубины и размера диагностики", "gateway", "TestO03DiagnosticLimits"),
    "O-03-order-limits": ("P0", "order-service/internal/observe/diagnostic.go", "Обрезка длинной диагностики до статуса payload_omitted", "order-service", "TestO03OversizedDiagnosticUsesOmissionStatus"),
}

for boundary in ("empty name", "name 129", "name 128", "bad email", "email over 254",
                 "password 7", "password 8", "password 72 bytes", "password 73 bytes"):
    GO_RULES["N-01c-" + boundary.replace(" ", "-")] = (
        "P0", "identity-service/main.go", "Граница валидации регистрации: " + boundary,
        "identity-service", "TestN01RegistrationBoundaries/" + boundary.replace(" ", "_"),
    )

# Local provider fixtures prove contract behavior; they do not prove access to the bank.
RULES["N-20c"] = ("P0", "integration-mock/business_store.go; integration-mock/main.go; notification-service/business.go", "После send/rollback и рестарта mail-mock одна доставка, один SQL-эффект и догнавший offset")
UI_ASSERTIONS = {
    "UI-payment-diagnostics": "Диагностика оплаты не раскрывает код билета и платёжную ссылку",
    "UI-sber-cart-return": "Пустое тело оплаты, переход без Referer, возврат браузера не выдаёт билет до серверного refresh",
    "UI-sber-status": "Сценарий mock скрыт; кнопки, ссылка и обновление соответствуют сохранённому статусу оплаты",
    "UI-sber-refund": "Неопределённый или завершённый возврат блокирует повторную оплату и использование билета",
    "UI-sber-pending-final": "Противоречивое PENDING/final скрывает банковскую ссылку и не разрешает повторную оплату",
    "UI-sber-zero-id": "Ссылка с нулевым ID банка не показана и не открывается",
    "UI-sber-unsafe-link": "Небезопасная ссылка не показана и не открывается; отображена причина недоступности",
    "UI-sber-return-login": "Параметры возврата удалены до входа; после входа виден прежний ожидающий заказ",
    "UI-sber-legacy-mock": "Legacy mock остаётся mock после смены режима; недоступный провайдер не подменяется",
    "UI-sber-expired": "У истёкшего заказа без списания скрыты переход на банк и повторная оплата",
    "UI-sber-final-retry": "Только окончательное завершение попытки без списания позволяет новую попытку",
}
for _, name, _ in cases:
    if name.startswith("UI-sber-") or name == "UI-payment-diagnostics":
        key = max((key for key in UI_ASSERTIONS if name == key or name.startswith(key + "-")), key=len)
        RULES[name] = ("P0", "gateway/web/app.js; gateway/shop.go", UI_ASSERTIONS[key] + "; " + name)


def register_go(group, module, code, test, assertion, children=()):
    for child in children or (None,):
        name = group + ("-" + child.replace("_", "-") if child is not None else "")
        GO_RULES[name] = ("P0", code, assertion + ("; фикстура: " + child if child is not None else ""),
                          module, test + ("/" + child if child is not None else ""))

register_go(
    "BANK-status", "order-service",
    "order-service/sber.go",
    "TestSberStatusFinancialContract",
    "Состояние и финансовые поля банка согласованы; противоречивый ответ возвращает UNKNOWN/nonfinal и ошибку",
    (
        "0", "2", "4", "5", "6", "amount", "missing_amount", "currency", "merchant", "bank_id",
        "missing_bank_id", "duplicate_bank_id", "duplicate_empty_bank_id", "contradictory_top_bank_id",
        "empty_top_bank_id", "case_conflict", "terminal", "missing_terminal", "status", "two_stage",
        "missing_status", "action", "missing_action", "missing_info", "approved", "negative", "zero_deposit",
        "partial_refund", "payment_state", "pending_with_money", "paid_with_refund_operation",
        "paid_with_reversal_operation", "partial_authorization", "unknown_operation",
        "missing_operation_amount", "optional_fields_0", "optional_fields_2",
    ),
)

register_go(
    "BANK-callback", "order-service",
    "order-service/sber_callback.go",
    "TestSberCallbackOnlyAcceptsDocumentedTrigger",
    "Некорректное уведомление и недокументированные подпись/checksum отвергнуты декодером",
    (
        "null", "array", "malformed", "trailing", "duplicate", "forged_signature", "forged_checksum",
        "null_status", "unknown_status", "string_status", "subscription", "wrong_case", "invalid_bank_id",
        "invalid_merchant_id", "oversized",
    ),
)

register_go(
    "BANK-refund", "order-service",
    "order-service/sber.go",
    "TestSberRefundContradictionsAndPendingResult",
    "Неподтверждённый или противоречивый возврат возвращает UNKNOWN/nonfinal и ошибку",
    (
        "unknown_initial", "not_paid", "rejected", "unconfirmed", "wrong_refund_id", "partial",
        "missing_operation", "duplicate_refund", "unknown_post",
    ),
)

register_go(
    "BANK-cancel", "order-service",
    "order-service/sber.go",
    "TestSberCancelNeverPromisesATombstone",
    "Отмена не обещает запрет позднего списания без подтверждённого полного reversal",
    (
        "pending", "already_paid", "rejected", "unknown_initial", "full_reversal", "partial_reversal",
        "unproven_reversal",
    ),
)

register_go(
    "BANK-errors", "order-service",
    "order-service/sber.go",
    "TestSberTransportAndMalformedBodiesFailSafely",
    "Ошибка HTTP, транспорта или формата не подтверждает деньги и не раскрывает банковский ответ",
    (
        "html", "malformed", "missing_code", "numeric_code", "trailing", "duplicate", "oversized", "http_error",
        "register_rejected", "invalid_link", "transport_context.deadlineExceededError",
        "transport_*errors.errorString",
    ),
)

register_go(
    "BANK-ConfigurationFailsClosed", "order-service",
    "order-service/sber.go",
    "TestSberConfigurationFailsClosed",
    "Отсутствующая или неверная конфигурация не создаёт банковский клиент и не раскрывает секрет",
)

register_go(
    "BANK-config-missing", "order-service",
    "order-service/sber.go",
    "TestSberConfigurationFailsClosed",
    "При отсутствии обязательного параметра клиент не создаётся; ошибка называет параметр без секрета",
    ("missing_SBER_USERNAME", "missing_SBER_PASSWORD", "missing_SBER_TERMINAL_ID", "missing_SBER_RETURN_URL",),
)

register_go(
    "BANK-config-invalid", "order-service",
    "order-service/sber.go",
    "TestSberConfigurationFailsClosed",
    "Неверная конфигурация отклонена без секретов в ошибке",
    (
        "SBER_USERNAME_invalid_m", "SBER_PASSWORD_invalid_a", "SBER_TERMINAL_ID_invalid_7",
        "SBER_RETURN_URL_invalid_j", "SBER_RETURN_URL_invalid_h", "SBER_RETURN_URL_invalid_h#01",
        "SBER_RETURN_URL_invalid_h#02", "SBER_RETURN_URL_invalid_h#03", "SBER_RETURN_URL_invalid_h#04",
        "SBER_HTTP_TIMEOUT_invalid_u", "SBER_HTTP_TIMEOUT_invalid_0", "SBER_HTTP_TIMEOUT_invalid_1",
        "SBER_CA_FILE_invalid_a",
    ),
)

register_go(
    "BANK-IdentityAndClientPolicy", "order-service",
    "order-service/sber.go",
    "TestSberIdentityAndClientPolicy",
    "Клиент ограничивает timeout, TLS и redirect; идентичность привязана к тестовому мерчанту",
)

register_go(
    "BANK-RegisterWireContract", "order-service",
    "order-service/sber.go",
    "TestSberRegisterWireContract",
    "Регистрация отправляет серверные сумму, валюту, номер попытки и разрешённые URL",
)

register_go(
    "BANK-RegistrationDuplicateRecoversByMerchantNumber", "order-service",
    "order-service/sber.go",
    "TestSberRegistrationDuplicateRecoversByMerchantNumber",
    "Дубликат регистрации восстанавливается по стабильному номеру магазина",
)

register_go(
    "BANK-RequestValidationDoesNotSend", "order-service",
    "order-service/sber.go",
    "TestSberRequestValidationDoesNotSend",
    "Некорректная попытка не вызывает банк",
)

register_go(
    "BANK-RefundIdempotencyAndAuthoritativeConfirmation", "order-service",
    "order-service/sber.go",
    "TestSberRefundIdempotencyAndAuthoritativeConfirmation",
    "Повтор полного возврата использует прежний ID и авторитетное подтверждение статуса",
)

register_go(
    "BANK-UntrustedTLSAndOptionalCA", "order-service",
    "order-service/sber.go",
    "TestSberUntrustedTLSAndOptionalCA",
    "Недоверенный TLS отвергнут; явный CA позволяет проверенное соединение",
)

register_go(
    "BANK-PaymentURLIsBoundToTestBankOrder", "order-service",
    "order-service/sber.go",
    "TestSberPaymentURLIsBoundToTestBankOrder",
    "Разрешена только страница тестового банка с точным ID операции",
)

register_go(
    "BANK-SpansContainNoBankData", "order-service",
    "order-service/sber.go",
    "TestSberSpansContainNoBankData",
    "Спаны не содержат банковских тел, ссылок и секретов",
)

register_go(
    "GW-callback", "gateway",
    "gateway/shop.go; gateway/payment.go",
    "TestSberCallbackBoundary",
    "Gateway проверяет формат уведомления; неверное не достигает сервиса, cookie и Authorization не делегируются",
    (
        "valid", "failed_operation", "signature", "checksum", "url", "duplicate", "unknown_operation",
        "subscription", "additional_parameters", "bad_merchant_ID", "zero_ID", "unknown_status",
        "string_status", "bad_bank_ID", "missing_field", "null", "array", "trailing_object", "too_large",
        "wrong_content_type",
    ),
)

register_go(
    "GW-link", "gateway",
    "gateway/shop.go; gateway/payment.go",
    "TestSberPaymentURLBoundary",
    "Gateway выдаёт только разрешённую HTTPS ссылку тестового банка; небезопасная возвращает 502 без отражения URL",
    (
        "valid", "http", "foreign", "userinfo", "port", "fragment", "extra_query", "wrong_page", "bad_ID",
        "zero_ID", "encoded_query_key",
    ),
)

register_go(
    "GW-payment-privacy", "gateway",
    "gateway/shop.go",
    "TestPaymentResponsePrivacy",
    "Страницы и ответы платежей имеют no-store и no-referrer",
)

register_go(
    "MAIL-history-dedupe", "integration-mock",
    "integration-mock/business_store.go; integration-mock/main.go",
    "TestBusinessDedupBeyondHistoryWindow",
    "Повтор события за границей окна истории не создаёт вторую доставку",
)

register_go(
    "MAIL-journal-recovery", "integration-mock",
    "integration-mock/business_store.go",
    "TestBusinessJournalRecoveryAndBoundedHistory",
    "Журнал восстанавливается после рестарта, видимая история ограничена без потери ключей дедупликации",
)

register_go(
    "MAIL-journal-fail-closed", "integration-mock",
    "integration-mock/business_store.go",
    "TestBusinessJournalFailsClosed",
    "Повреждённый или недоступный журнал не позволяет принять неподтверждённую доставку",
)

register_go(
    "MAIL-restart-dedupe", "integration-mock",
    "integration-mock/business_store.go; integration-mock/main.go",
    "TestBusinessDeliverySurvivesRestart",
    "Рестарт почтового мока сохраняет прежний внешний эффект и дедупликацию",
)

register_go(
    "PAY-lock-and-expiry", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_expiry.go",
    "TestPaymentDatabaseRegression",
    "HTTP банка не удерживает блокировку заказа; проблемный резерв не мешает следующему истечению",
    (
        "HTTP_payment_does_not_hold_order_lock", "poison_expiry_does_not_block_next_order",
        "SQL_poison_expiry_does_not_block_next_order",
    ),
)

register_go(
    "BANK-database-recovery", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestSberPaymentDatabase",
    "Потерянный ответ регистрации восстанавливается по исходной попытке; оплата и полный возврат единичны",
    ("lost_register_response_status_and_full_refund_use_original_attempt",),
)

register_go(
    "PAY-before-expiry", "order-service",
    "order-service/payment_lifecycle.go",
    "TestPaymentLifecycleDatabase",
    "Подтверждённая до истечения оплата выпускает билеты и событие ровно один раз",
    ("payment_confirmed_before_expiry_issues_once",),
)

register_go(
    "BANK-redirect", "order-service",
    "order-service/sber.go",
    "TestSberNeverFollowsRedirects",
    "Ответ redirect не вызывает второго запроса и не подтверждает регистрацию",
    (
        "301_same_origin", "301_production", "301_loopback", "302_same_origin", "302_production",
        "302_loopback", "303_same_origin", "303_production", "303_loopback", "307_same_origin",
        "307_production", "307_loopback", "308_same_origin", "308_production", "308_loopback",
    ),
)

register_go(
    "PAY-mode", "order-service",
    "order-service/business.go; order-service/payment_lifecycle.go",
    "TestPaymentLifecycleDatabase",
    "Checkout фиксирует провайдера; смена режима не направляет старый mock-заказ в банк",
    ("checkout_binds_provider_and_mode_switch_preserves_old_mock",),
)

register_go(
    "PAY-two-replicas", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Две реплики регистрируют одну операцию со стабильным номером попытки",
    ("two_replicas_one_registration_and_stable_attempt",),
)

register_go(
    "PAY-late-resale", "order-service",
    "order-service/payment_expiry.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Позднее списание возвращается без билетов и изменения новой резервации",
    ("late_charge_after_resale_refunds_without_touching_new_reservation",),
)

register_go(
    "PAY-refund-reuse", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Неопределённый возврат сверяется и повтор использует прежний полный номер возврата",
    ("uncertain_refund_reconciles_then_reuses_same_full_refund_number",),
)

register_go(
    "PAY-manual-review", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "После ограниченных повторов UNKNOWN попадает в ручную очередь; дальнейшие попытки только читают статус",
    ("bounded_unknown_refunds_enter_manual_review_and_only_read_status",),
)

register_go(
    "PAY-expired-backoff", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Истёкшая pending операция сверяется с backoff и обнаруживает позднее списание",
    ("expired_pending_bank_operation_backs_off_and_still_catches_late_charge",),
)

register_go(
    "PAY-refund-lease", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Окончательный возврат делает старый lease статуса оплаты недействительным",
    ("terminal_refund_invalidates_inflight_payment_status_lease",),
)

register_go(
    "PAY-callback-schedule", "order-service",
    "order-service/payment_callback.go; order-service/payment_recovery.go",
    "TestPaymentLifecycleDatabase",
    "Callback только планирует сверку известной пары без HTTP к провайдеру",
    ("callback_only_schedules_known_pair_without_provider_HTTP",),
)

register_go(
    "PAY-lease-recovery", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentLeaseRecoveryDatabase",
    "Вторая реплика восстанавливает истёкший lease; запоздалый ответ первой не применяется",
    ("expired_lease_second_replica_recovers_and_ignores_late_register_response",),
)

register_go(
    "PAY-migration", "order-service",
    "order-service/migrations/007_payment_lifecycle.sql",
    "TestPaymentMigrationDatabase",
    "Миграция 006 сохраняет идентичность незавершённых намерений и терминальных mock-заказов",
    ("schema006_unfinished_intents_and_terminal_mock_orders_keep_identity",),
)

register_go(
    "PAY-callback-order", "order-service",
    "order-service/payment_callback.go; order-service/payment_recovery.go",
    "TestPaymentCallbackOrderDatabase",
    "Дубли и обратный порядок callback не откатывают PAID и не дублируют эффект",
    ("duplicate_and_reverse_order_callbacks_never_regress_or_duplicate_paid",),
)

register_go(
    "PAY-mock-refund-eight", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestMockRefundStatusRecoveryDatabase",
    "После восьми потерь ответа и рестарта реальный mock-возврат подтверждается без нового POST",
    ("actual_refund_lost_eight_responses_restarts_and_recovers_without_POST",),
)

register_go(
    "PAY-sber-refund-restart", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestSberRefundRestartDatabase",
    "Новый экземпляр сервиса подтверждает потерянный ответ возврата по статусу без нового POST",
    ("lost_refund_response_reconstructed_service_confirms_by_status_without_POST",),
)

register_go(
    "PAY-result-contradiction", "order-service",
    "order-service/payment_recovery.go",
    "TestPaymentResultDatabaseRejectsContradictions",
    "Противоречивый результат провайдера не создаёт PAID, билет или финансовый эффект",
    (
        "amount", "currency", "merchant_number", "bank_id", "unknown_state", "nonfinal_success",
        "foreign_form_url",
    ),
)

register_go(
    "GW-link-state", "gateway",
    "gateway/payment.go",
    "TestSberLinkStateBoundary",
    "Несогласованное состояние заказа или попытки не выдаёт банковскую ссылку",
    ("cancelled", "expired", "merchant_changed", "final_attempt", "pending_final", "refund_pending",),
)

register_go(
    "MOCK-refund-readonly", "payment-mock",
    "payment-mock/main.go",
    "TestLookupRecoversConfirmedRefundReadOnlyAfterLostResponses",
    "После потери ответов lookup восстанавливает полный возврат без повторной записи",
)

register_go(
    "MOCK-refund-corruption", "payment-mock",
    "payment-mock/main.go",
    "TestLookupRejectsCorruptConfirmedRefund",
    "Повреждённый подтверждённый возврат отвергнут с 503 без изменения истории",
    (
        "order_id", "amount", "row_amount", "missing_refund_id", "status", "mock", "payment_id", "cancelled",
        "invalid_refund_id",
    ),
)

register_go(
    "MOCK-cancel-tombstone", "payment-mock",
    "payment-mock/main.go",
    "TestCancellationTombstoneLookupContract",
    "Отмена сохраняет tombstone; lookup не допускает позднего списания и возвращает исходный эффект",
    ("without_payment", "after_payment",),
)

register_go(
    "MOCK-diagnostic-privacy", "payment-mock",
    "payment-mock/main.go",
    "TestPaymentDiagnosticsExcludeUntrustedIdentifiers",
    "Диагностика не отражает недоверенные идентификаторы клиента",
)

register_go(
    "MOCK-payment-corruption", "payment-mock",
    "payment-mock/main.go",
    "TestLookupRejectsCorruptSavedPayment",
    "Повреждённая сохранённая оплата отвергнута без изменения истории и ложного подтверждения денег",
    ("order_id", "row_amount", "missing_payment_id", "unexpected_refund_id", "unknown_field", "null_field",),
)

register_go(
    "PAY-manual-refund-recovery", "order-service",
    "order-service/payment_recovery.go",
    "TestMockRefundStatusRecoveryDatabase",
    "Ручной возврат восстанавливается чтением статуса без изменения терминальной оплаты",
    ("manual_refund_status_recovers_read_only_with_terminal_payment_unchanged",),
)
register_go(
    "PAY-historical-status", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentHistoricalStatusDatabase",
    "После смены провайдера сохраняется терминальный статус; старый банк не вызывается, новая операция недоступного мерчанта запрещена",
    ("paid_status_survives_provider_change", "refunded_status_survives_provider_change",
     "cancelled_without_charge_status_survives_provider_change"),
)

register_go(
    "PAY-attempt-history", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestSberAttemptHistoryDatabase",
    "Полный возврат второй оплаченной попытки сохраняет первую отменённую reversal-попытку неизменной и окончательной",
    ("second_attempt_refund_preserves_first_reversed_attempt",),
)

register_go(
    "PAY-final-cancel-history", "order-service",
    "order-service/payment_lifecycle.go; order-service/payment_recovery.go",
    "TestPaymentTerminalHistoryDatabase",
    "Отмена без списания освобождает места один раз и сохраняет всю запись окончательной оплаты неизменной",
    ("cancel_preserves_latest_final_DECLINED_payment_record", "cancel_preserves_latest_final_CANCELLED_payment_record"),
)
register_go(
    "PAY-callback-accelerate", "order-service",
    "order-service/payment_callback.go",
    "TestSberCallbackScheduleDatabase",
    "Callback один раз ускоряет реальный двухсекундный polling с нижней границей в секунду и не вызывает провайдера",
    ("real_pending_registration_schedule_accelerates_once_without_HTTP",),
)
register_go(
    "PAY-callback-guards", "order-service",
    "order-service/payment_callback.go",
    "TestSberCallbackScheduleDatabase",
    "Callback не меняет запись или расписание при backoff, ручном разборе, активном lease и окончательном результате; HTTP отсутствует",
    ("backoff_preserves_schedule_and_provider_silence", "manual_preserves_schedule_and_provider_silence",
     "active_lease_preserves_schedule_and_provider_silence", "final_preserves_schedule_and_provider_silence"),
)
register_go(
    "PAY-expiry-locked-offer", "order-service",
    "order-service/payment_expiry.go",
    "TestReservationExpiryOfferLockDatabase",
    "Блокировка предложения не мешает освободить независимый истёкший резерв",
    ("locked_offer_does_not_block_independent_expired_reserve",),
)
register_go(
    "N-06-capacity-null-database", "order-service",
    "order-service/business.go",
    "TestOfferNumericDatabase",
    "Null capacity отклонена без изменения остатка; целочисленный ноль допустим при отсутствии занятых мест",
    ("null_capacity_is_rejected_without_stock_change_and_integer_zero_remains_valid",),
)

register_go(
    "N-06-gateway-exact-numbers", "gateway",
    "gateway/shop.go",
    "TestShopExactNumericLiterals",
    "Gateway сохраняет исходный JSON literal до бизнес-валидации без float64 округления; ответ совпадает с проверкой int64",
    ("quantity_fractional_boundary", "price_fractional_boundary", "capacity_fractional_boundary", "large_exact_capacity",
     "UI_quantity", "UI_price", "UI_capacity", "valid_money", "decimal_notation", "exponent_notation"),
)
register_go(
    "O-03-gateway-number-diagnostics", "gateway",
    "gateway/telemetry.go",
    "TestShopNumberDiagnosticAllowlist",
    "Разрешённые целочисленные диагностические поля сохранены; дробные, экспоненциальные и приватные числовые поля скрыты",
)

register_go(
    "PAY-expiry-batch-starvation", "order-service",
    "order-service/payment_expiry.go",
    "TestReservationExpiryBatchDatabase",
    "Двадцать ранних резервов заблокированного предложения не мешают истечению двадцать первого независимого заказа",
    ("twenty_locked_early_reserves_do_not_starve_twenty_first_independent_order",),
)
register_go(
    "PAY-expiry-poison-cursor", "order-service",
    "order-service/payment_expiry.go",
    "TestReservationExpiryBatchDatabase",
    "Курсор проходит SQL poison при ограниченном трёхсекундном проходе, возвращается к восстановленной голове и обрабатывает новый резерв",
    ("cursor_crosses_timeboxed_poison_then_wraps_to_recovered_head_and_new_reserve",),
)
register_go(
    "PAY-combined-late-charge-recovery", "order-service",
    "order-service/payment_expiry.go; order-service/payment_recovery.go; order-service/payment_lifecycle.go",
    "TestPaymentCombinedRecoveryDatabase",
    "Позднее списание после истечения и rollback компенсируется одним возвратом; перепроданное оплаченное место и билеты другого покупателя сохранены",
    ("late_charge_after_expiry_rollback_refunds_once_and_preserves_resold_paid_seat",),
)

register_go(
    "N-02b-authenticated-request-clone", "order-service",
    "order-service/business.go; order-service/payment_lifecycle.go",
    "TestShopRequestCloneDatabase",
    "Авторизация определяет владельца: чужая сессия даёт 403 без регистрации платежа, сессия владельца даёт 200 и одну регистрацию; входной gRPC-запрос неизменен",
    ("authenticated_actor_overrides_spoof_without_mutating_original_request",),
)

register_go(
    "N-02b-payment-ownership", "order-service",
    "order-service/business.go; order-service/payment_lifecycle.go",
    "TestPaymentOwnershipValidationDatabase",
    "Чужая оплата/отмена даёт 403 до проверки подложных полей; владелец по-прежнему получает 400 за подложные поля без вызова провайдера",
    ("foreign_pay_checks_ownership_before_forbidden_fields", "foreign_cancel_checks_ownership_before_forbidden_fields",
     "owner_pay_still_rejects_forbidden_fields", "owner_cancel_still_rejects_forbidden_fields"),
)

register_go(
    "PAY-refund-unresolved-status", "order-service",
    "order-service/payment_recovery.go",
    "TestSberRefundUnresolvedStatusDatabase",
    "При возврате PAID устаревшие статусы 0/5, неокончательный 6 и ошибки не сбрасывают бюджет повторов; достигнут ручной разбор, затем возврат подтверждается только чтением статуса",
    ("stale_created_and_processing_reach_manual_then_read_only_refund_confirmation",
     "nonfinal_declined_reaches_manual_then_read_only_refund_confirmation",
     "alternating_errors_and_stale_pending_reach_manual_then_read_only_refund_confirmation"),
)

REQUIREMENTS = {
    "FR-1": ("PARTIAL", "F-03, E-01", "Заявка MVP, полный набор юридических, контактных и банковских реквизитов отложен"),
    "FR-2": ("PARTIAL", "N-05a", "Валидация обязательных полей формы MVP до модерации"),
    "FR-3": ("PARTIAL", "F-04, F-06, E-01", "Одобрение создаёт черновик аттракциона, организатор отдельно публикует карточку"),
    "FR-4": ("PARTIAL", "F-06, N-05b, N-06a, N-06c, N-06e", "Редактирование описания, цены и мест; фото и расписание отложены"),
    "FR-5": ("TESTED_BY", "F-19, E-04", "Количество проданных билетов и выручка по карточкам своего вендора"),
    "FR-6": ("TESTED_BY", "F-01, F-02, S-03, N-01a, N-01b", "Регистрация и вход по email и паролю, завершение сессии"),
    "FR-7": ("TESTED_BY", "F-07, S-02", "Каталог опубликованных карточек и фильтры по городу и категории"),
    "FR-8": ("PARTIAL", "F-06, S-02, E-02", "Описание, цена и доступность в карточке MVP; фотографии отложены"),
    "FR-9": ("PARTIAL", "F-08, F-09, F-10, E-02", "Один заказ с билетами разных вендоров; абонементы отложены"),
    "FR-10": ("PARTIAL", "F-11, F-12, N-10c, N-11a, E-02, E-05, BANK-status, BANK-database-recovery, UI-sber-status, PAY-mode, PAY-two-replicas, PAY-result-contradiction, PAY-migration", "Покупка через mock и локальные контрактные проверки sber-test; реальный банковский прогон учитывается отдельно"),
    "FR-11": ("PARTIAL", "F-11, F-20, E-02", "Уникальный код билета в кабинете и доставка события в mail-mock; письмо с билетом отложено"),
    "FR-12": ("TESTED_BY", "F-13, E-03", "История и детали собственных покупок в кабинете"),
    "FR-13": ("PARTIAL", "F-14, F-15, F-16, N-15b, E-03", "Отмена и возврат за билет через mock; политика срока до посещения требует решения"),
    "FR-14": ("DEFERRED", "", "Право оставить отзыв и оценку после покупки"),
    "FR-15": ("TESTED_BY", "F-09, F-11, F-19, N-17", "Комиссия с продажи, округление по позициям и выручка после комиссии"),
    "FR-16": ("TESTED_BY", "F-11, F-12, E-02, PAY-before-expiry, PAY-late-resale, PAY-callback-order", "Автоматическое создание уникальных билетов при оплате"),
    "FR-17": ("TESTED_BY", "F-04, F-05, N-05c, E-01", "Администратор одобряет или отклоняет заявку, причина отказа сохраняется"),
    "FR-18": ("PARTIAL", "F-03, F-04, F-05, E-01", "Управление заявками; полное управление вендорами и аттракционами отложено"),
    "FR-19": ("PARTIAL", "F-20, O-01, N-20c, MAIL-restart-dedupe", "События покупки доставляются в mail-mock; email и все статусы заявки отложены"),
    "FR-20": ("PARTIAL", "F-15, F-16, N-13a, N-13b, E-03, BANK-refund, UI-sber-refund, PAY-refund-reuse, PAY-manual-review, PAY-mock-refund-eight, PAY-sber-refund-restart", "Полный возврат mock и локальные банковские контракты, повтор и восстановление; реальный банковский возврат отдельно"),
    "FR-21": ("DEFERRED", "", "Отображение среднего рейтинга и отзывов на карточке"),
    "FR-22": ("DEFERRED", "", "Бонусы, правила начисления и списания требуют решения"),
    "FR-23": ("DEFERRED", "", "Промокоды, правила применения требуют решения"),
    "FR-24": ("PARTIAL", "F-06, N-16", "Ручное изменение базовой цены и фиксация цены заказа; динамические скидки и наценки отложены"),
    "NFR-1": ("TESTED_BY", "L-01", "Среднее время API и готовности страницы при 100 пользователях"),
    "NFR-2": ("PARTIAL", "H-01, H-02, H-03a, PAY-lease-recovery, PAY-refund-lease", "HA-проверки стенда, доступность за период не подтверждена"),
    "NFR-3": ("PARTIAL", "F-01, F-02, N-03, O-03", "Хэширование паролей, защита сессии и фильтрация секретов; HTTPS и оценка обработки персональных данных отложены"),
    "NFR-4": ("PARTIAL", "F-11, N-10c, N-11a, O-03, BANK-callback, GW-callback, GW-link", "Redirect на страницу тестового банка без сбора реквизитов; локальные контракты не подтверждают реальный банковский прогон"),
    "NFR-5": ("PARTIAL", "H-01, L-01", "Две реплики gateway и orders; масштабирование остальных служб отдельно не подтверждено"),
    "NFR-6": ("TESTED_BY", "E-01, E-02, E-03, E-04, E-05, E-06, UI-sber", "Браузерный набор Chrome, Яндекс Браузера и Edge; адаптивность на 360/390/1440 px"),
    "NFR-7": ("PARTIAL", "O-01, O-02, O-03", "Трассы и логи контейнеров, централизованное хранение отложено"),
    "NFR-8": ("TESTED_BY", "E-02-NFR-8", "Не более четырёх обязательных этапов покупки"),
    "NFR-9": ("DEFERRED", "", "Ежедневное резервное копирование; репликация и failover проверяются отдельно"),
}


def evidence(paths, revision):
    observations = {}
    for path in paths:
        report = json.loads(path.read_text(encoding="utf-8"))
        if report["source_sha256"] != revision:
            raise ValueError(f"Report belongs to a different source revision: {path}")
        rows = [*report.get("cases", []), *(row for module in report.get("modules", {}).values()
                                                   for row in module.get("cases", []))]
        valid = (report.get("status") == "PASS" and not report.get("error") and not report.get("cleanup_error")
                 and all(row.get("status") == "PASS" for row in rows)
                 and all(module.get("status", "PASS") == "PASS" for module in report.get("modules", {}).values()))
        integrity = {"run_id": report["run_id"], "status": "PASS" if valid else "FAIL"}
        if not valid:
            integrity["reason"] = "report_not_successful"
            integrity["report_status"] = report.get("status", "MISSING")
            integrity["has_error"] = bool(report.get("error"))
            integrity["has_cleanup_error"] = bool(report.get("cleanup_error"))
        observations.setdefault("__reports__", []).append(integrity)
        observations.setdefault("__documents__", []).append(report)

        def record(status):
            row = {"run_id": report["run_id"], "status": status}
            if status not in {"PASS", "FAIL", "SKIP", "BLOCKED"}:
                row.update(status="FAIL", reason="unknown_result_status")
            elif not valid and status == "PASS":
                row.update(status="BLOCKED", original_status=status, reason="report_not_successful")
            return row

        for result in report.get("cases", []):
            observations.setdefault(result["id"], []).append(record(result["status"]))
        for module, result in report.get("modules", {}).items():
            for test in result.get("cases", []):
                name = module + ":" + test["test"]
                observations.setdefault(name, []).append(record(test["status"]))
    return observations


def outcome(name, suite, priority, code, assertion, records):
    status = next((failure for failure in ("FAIL", "SKIP", "BLOCKED") if any(row["status"] == failure for row in records)),
                  "PASS" if records else "BLOCKED")
    if any(row["status"] not in {"PASS", "FAIL", "SKIP", "BLOCKED"} for row in records):
        status = "FAIL"
    return {"id": name, "suite": suite, "priority": priority, "code": code, "assertion": assertion,
            "status": status, "evidence": records}


def required_evidence(documents):
    """Check required runs separately from the measured business outcomes."""
    from coverage_run import DB_TESTS

    def successful(report):
        return report.get("status") == "PASS" and not report.get("error") and not report.get("cleanup_error")

    def complete(report, suite):
        expected = {name for group, name, _ in cases if group == suite}
        results = report.get("cases", [])
        return (successful(report) and report.get("suite") == suite and expected
                and expected <= {row["id"] for row in results if row.get("status") == "PASS"}
                and all(row.get("status") == "PASS" for row in results))

    def covered(counts):
        covered, total = counts.get("covered"), counts.get("total")
        return (type(covered) is int and type(total) is int and 0 <= covered <= total
                and total > 0 and covered * 100 >= total * 85)

    def go_complete(report):
        modules = report.get("modules", {})
        if not successful(report) or not set(GO_MODULES) <= modules.keys() or report.get("missing_db_tests"):
            return False
        observed = set()
        for module in GO_MODULES:
            result = modules[module]
            results = result.get("cases", [])
            if (result.get("status") != "PASS" or not results
                    or not all(row.get("status") == "PASS" for row in results)
                    or result.get("coverage", {}).get("status") != "PASS" or not covered(result["coverage"])):
                return False
            observed.update(row["test"] for row in results)
        overall = report.get("overall", {})
        return (DB_TESTS <= observed and covered(overall)
                and all(overall.get(key) == sum(modules[module]["coverage"][key] for module in GO_MODULES)
                        for key in ("covered", "total")))

    checks = []
    def add(name, assertion, candidates, passed, detail):
        checks.append({"id": name, "status": "PASS" if passed else "FAIL" if candidates else "BLOCKED",
                       "assertion": assertion, "detail": detail,
                       "run_ids": sorted({report["run_id"] for report in candidates})})

    functional = [report for report in documents if report.get("suite") == "functional"]
    functional_ids = {report["run_id"] for report in functional if complete(report, "functional")}
    add("RUN-functional-twice", "Два полных успешных functional с различными run_id", functional,
        len(functional_ids) >= 2, f"Полных независимых прогонов: {len(functional_ids)}; требуется 2")
    for browser in ("chrome", "edge", "yandex"):
        candidates = [report for report in documents if report.get("suite") == "browser"
                      and report.get("observations", {}).get("browser", {}).get("name") == browser]
        passed = any(complete(report, "browser") and isinstance(
            report["observations"]["browser"].get("version"), str) and re.fullmatch(
                r"[0-9]+(?:\.[0-9]+)+", report["observations"]["browser"]["version"]) for report in candidates)
        add("RUN-browser-" + browser, "Полный успешный browser на " + browser + " с версией", candidates,
            passed, "Нужен полный browser-отчёт с названием и версией " + browser)
    javascript = [report for report in documents if report.get("suite") == "browser" and "javascript" in report]
    add("COVERAGE-javascript", "Покрытие операторов собственного JS не ниже 85%", javascript,
        any(complete(report, "browser") and covered(report["javascript"]) for report in javascript),
        "Нужен полный успешный browser-отчёт с javascript.covered/total >=85%")
    go = [report for report in documents if "modules" in report]
    add("COVERAGE-go", "Все 6 Go модулей и взвешенный итог >=85%, обязательные DB без SKIP", go,
        any(go_complete(report) for report in go), "Нужен полный успешный go-coverage.json всех 6 модулей")
    return checks


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("report", type=Path, nargs="*")
    parser.add_argument("--output", type=Path)
    parser.add_argument("--gate", action="store_true", help="Exit nonzero when any mandatory outcome is unresolved.")
    args = parser.parse_args()
    revision = source_hash()
    records = evidence(args.report, revision)
    registry = []
    checks = required_evidence(records.get("__documents__", []))
    checks.append(outcome("REPORT-integrity", "evidence", "P0", "platform/tests/acceptance_matrix.py",
                          "Все использованные отчёты завершены успешно; SKIP и FAIL детей видны отдельно",
                          records.get("__reports__", [])))
    for suite, name, _ in cases:
        key = max((prefix for prefix in RULES if name == prefix or name.startswith(prefix + "-")), key=len)
        registry.append(outcome(name, suite, *RULES[key], records.get(name, [])))
    for name, (priority, code, assertion, module, test) in GO_RULES.items():
        registry.append(outcome(name, "go", priority, code, assertion, records.get(module + ":" + test, [])))
    summary = Counter(row["status"] for row in registry)
    critical = Counter(row["status"] for row in registry if row["priority"] == "P0")
    requirement_ids = [f"FR-{index}" for index in range(1, 25)] + [f"NFR-{index}" for index in range(1, 10)]
    requirements = {}
    for name in requirement_ids:
        status, linked, detail = REQUIREMENTS[name]
        requirements[name] = {"status": status, "cases": linked, "detail": detail}
    report = {"source_sha256": revision, "outcomes": registry, "counts": dict(summary), "critical": dict(critical),
              "coverage_percent": round(100 * summary["PASS"] / len(registry), 2), "requirements": requirements,
              "evidence_checks": checks,
              "evidence_status": "PASS" if all(row["status"] == "PASS" for row in checks) else "FAIL",
              "invalid_reports": [row for row in records.get("__reports__", []) if row["status"] != "PASS"],
              "external_bank": {"status": "BLOCKED", "included_in_local_gate": False, "detail": "Требуется отдельный прогон тестового мерчанта; локальные HTTP fixtures не являются банковским подтверждением"},
              "uncovered_p2": [row["id"] for row in registry if row["priority"] == "P2" and row["status"] != "PASS"]}
    report["logic_status"] = "PASS" if summary["PASS"] * 100 >= 85 * len(registry) and all(
        row["status"] == "PASS" or row["priority"] == "P2" for row in registry) else "FAIL"
    document = json.dumps(report, ensure_ascii=False, indent=2)
    if args.output:
        args.output.write_text(document, encoding="utf-8")
    else:
        print(document)
    return int(args.gate and (report["logic_status"] != "PASS" or report["evidence_status"] != "PASS"))


if __name__ == "__main__":
    raise SystemExit(main())
