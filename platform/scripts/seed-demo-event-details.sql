-- Explicit demo content refresh. Only the three original seed IDs are touched.
-- Venues/addresses are fictional; Unsplash photographs are illustrations.
-- Dates are relative to the day this script is run, in Europe/Moscow.
BEGIN;
UPDATE business_offers SET
 title='Планетарий: путешествие к звёздам',
 description='Демо-событие. Полёт сквозь галактики на большом куполе и знакомство с ночным небом. Продолжительность — 60 минут.',
 starts_at=((CURRENT_DATE + 2) + TIME '18:30') AT TIME ZONE 'Europe/Moscow',
 venue='Планетарий «Орбита»',
 address='Москва, ул. Звёздная, 12 (демо-адрес)',
 image_url='https://images.unsplash.com/photo-1446776811953-b23d57bd21aa?auto=format&fit=crop&w=1200&q=85'
WHERE id='offer-demo-1' AND vendor_id='vendor-demo';
UPDATE business_offers SET
 title='Тёплая глина: своя первая чашка',
 description='Демо-событие. Слепите чашку вручную под руководством мастера. Материалы включены, опыт не нужен. Занятие — 2 часа.',
 starts_at=((CURRENT_DATE + 3) + TIME '14:00') AT TIME ZONE 'Europe/Moscow',
 venue='Керамическая студия «Форма»',
 address='Москва, ул. Мастерская, 8 (демо-адрес)',
 image_url='https://images.unsplash.com/photo-1771523350488-32af5ba560e6?auto=format&fit=crop&w=1200&q=85'
WHERE id='offer-demo-2' AND vendor_id='vendor-demo';
UPDATE business_offers SET
 title='Верёвочный парк: выше привычного',
 description='Демо-событие. Маршрут среди деревьев, подвесные мосты и новые впечатления. Инструктаж и снаряжение включены. От 12 лет.',
 starts_at=((CURRENT_DATE + 9) + TIME '12:00') AT TIME ZONE 'Europe/Moscow',
 venue='Парк приключений «Высота»',
 address='Казань, Лесной парк, вход № 2 (демо-адрес)',
 image_url='https://images.unsplash.com/photo-1448375240586-882707db888b?auto=format&fit=crop&w=1200&q=85'
WHERE id='offer-demo-3' AND vendor_id='vendor-two';
COMMIT;
