-- R__demo_data: the mock CRM quotations and the calendar seed of the demo.
--
-- Repeatable: run it as often as you like, inside one transaction, after
--   SELECT set_config('org_agent.seed_today', 'YYYY-MM-DD', true),
--          set_config('org_agent.seed_tz', 'Asia/Taipei', true);
-- seed_tz is the organisation time zone (APP_TIMEZONE; any zone PostgreSQL
-- accepts after AT TIME ZONE). Every date is computed from the reference day
-- (a calendar day in seed_tz), which keeps "last quarter" and "next
-- Wednesday" meaningful whenever the demo is run:
--   W0 = Monday of the reference week, W1 = W0 + 7 days,
--   Q  = first day of the reference quarter, LQ = Q - 3 months.
-- Dates and wall-clock times are in seed_tz and stored as instants.
--
-- Quotations are upserted by id. Seed meetings (source = 'seed') are
-- replaced; meetings created by agents are never touched.

-- Quotations. subtotal, tax (5%) and total are derived from the items so
-- they can never disagree; quote_no = Q-<YYYYMM of the quote date>-<suffix>
-- and valid_until = quote date + 90 days.
WITH ref AS (
    SELECT today,
           date_trunc('quarter', today::timestamp)::date                        AS q,
           (date_trunc('quarter', today::timestamp) - interval '3 months')::date AS lq
    FROM (SELECT current_setting('org_agent.seed_today')::date AS today) AS setting
),
spec (id, customer_name, contact_name, sales_owner_id, sales_owner, quote_day, suffix, status,
      payment_terms, delivery_terms, notes, items) AS (
    SELECT 'quote-daan-01', '大安科技股份有限公司', '陳建宏 經理', 'emp-xiaoming', '王小明',
           ref.lq + 47, '017', 'negotiating', '月結 60 天', '下單後 6 週交貨',
           '客戶希望總價再降 3%，並將交期由 6 週縮短為 4 週；競爭對手提出相近規格方案。',
           '[{"name": "工業級邊緣運算閘道器 EG-500", "quantity": 40, "unit": "台", "unit_price": 18500, "amount": 740000},
             {"name": "設備監控雲平台授權（一年）", "quantity": 1, "unit": "套", "unit_price": 360000, "amount": 360000},
             {"name": "導入與教育訓練服務", "quantity": 1, "unit": "式", "unit_price": 100000, "amount": 100000}]'::jsonb
    FROM ref
    UNION ALL
    SELECT 'quote-daan-02', '大安科技股份有限公司', '陳建宏 經理', 'emp-xiaoming', '王小明',
           ref.lq + 75, '031', 'sent', '簽約後 30 天', '合約起始日生效',
           '現行維護合約將於下季到期，客戶詢問兩年期方案的折扣。',
           '[{"name": "年度維護合約續約（含到場服務）", "quantity": 1, "unit": "式", "unit_price": 180000, "amount": 180000}]'::jsonb
    FROM ref
    UNION ALL
    SELECT 'quote-hongyuan-01', '宏遠電子股份有限公司', '黃淑芬 副理', 'emp-xiaoming', '王小明',
           ref.lq + 20, '008', 'won', '月結 30 天', '下單後 4 週交貨',
           '已於上季簽約，第一批已出貨。',
           '[{"name": "智慧製造資料採集模組 DAQ-200", "quantity": 25, "unit": "組", "unit_price": 32000, "amount": 800000},
             {"name": "系統整合服務", "quantity": 1, "unit": "式", "unit_price": 150000, "amount": 150000}]'::jsonb
    FROM ref
    UNION ALL
    -- Early in a quarter Q+5 may still lie in the future: never quote ahead of today.
    SELECT 'quote-lianhe-01', '聯合精密工業股份有限公司', '吳志明 課長', 'emp-xiaohua', '陳小華',
           LEAST(ref.q + 5, ref.today), '042', 'sent', '月結 45 天', '下單後 5 週交貨',
           '客戶評估中，預計月底前回覆。',
           '[{"name": "機聯網閘道器 EG-300", "quantity": 60, "unit": "台", "unit_price": 12800, "amount": 768000},
             {"name": "遠端維運授權（一年）", "quantity": 1, "unit": "套", "unit_price": 120000, "amount": 120000}]'::jsonb
    FROM ref
    UNION ALL
    SELECT 'quote-beichen-01', '北辰生醫科技股份有限公司', '林雅婷 經理', 'emp-xiaoming', '王小明',
           ref.lq - 40, '003', 'lost', '月結 30 天', '下單後 6 週交貨',
           '客戶最終選擇競品，主因為價格與既有系統相容性。',
           '[{"name": "冷鏈溫控監測系統", "quantity": 1, "unit": "套", "unit_price": 560000, "amount": 560000},
             {"name": "無線感測器節點 TS-10", "quantity": 80, "unit": "個", "unit_price": 2500, "amount": 200000}]'::jsonb
    FROM ref
),
priced AS (
    SELECT spec.*,
           (SELECT sum((item ->> 'amount')::bigint) FROM jsonb_array_elements(spec.items) AS item) AS subtotal
    FROM spec
)
INSERT INTO mock_quotes (id, quote_no, customer_name, contact_name, sales_owner_id, sales_owner,
                         quote_date, valid_until, status, currency, subtotal, tax, total,
                         payment_terms, delivery_terms, items, notes)
SELECT id,
       'Q-' || to_char(quote_day, 'YYYYMM') || '-' || suffix,
       customer_name, contact_name, sales_owner_id, sales_owner,
       quote_day::timestamp AT TIME ZONE current_setting('org_agent.seed_tz'),
       (quote_day + 90)::timestamp AT TIME ZONE current_setting('org_agent.seed_tz'),
       status, 'TWD', subtotal, subtotal * 5 / 100, subtotal + subtotal * 5 / 100,
       payment_terms, delivery_terms, items, notes
FROM priced
ON CONFLICT (id) DO UPDATE SET
    quote_no       = EXCLUDED.quote_no,
    customer_name  = EXCLUDED.customer_name,
    contact_name   = EXCLUDED.contact_name,
    sales_owner_id = EXCLUDED.sales_owner_id,
    sales_owner    = EXCLUDED.sales_owner,
    quote_date     = EXCLUDED.quote_date,
    valid_until    = EXCLUDED.valid_until,
    status         = EXCLUDED.status,
    currency       = EXCLUDED.currency,
    subtotal       = EXCLUDED.subtotal,
    tax            = EXCLUDED.tax,
    total          = EXCLUDED.total,
    payment_terms  = EXCLUDED.payment_terms,
    delivery_terms = EXCLUDED.delivery_terms,
    items          = EXCLUDED.items,
    notes          = EXCLUDED.notes;

-- Calendar seed: replace the previous seed, keep agent-created meetings.
DELETE FROM mock_meetings WHERE source = 'seed';

-- day = days after W0 (0 = W0 Monday, 7 = W1 Monday).
WITH ref AS (
    SELECT date_trunc('week', current_setting('org_agent.seed_today')::date::timestamp)::date AS w0
)
INSERT INTO mock_meetings (id, owner_id, title, starts_at, ends_at, location, source)
SELECT spec.id, spec.owner_id, spec.title,
       ((ref.w0 + spec.day) + spec.starts)::timestamp AT TIME ZONE current_setting('org_agent.seed_tz'),
       ((ref.w0 + spec.day) + spec.ends)::timestamp AT TIME ZONE current_setting('org_agent.seed_tz'),
       spec.location, 'seed'
FROM ref,
     (VALUES
        ('seed-mtg-w0-mon',  'emp-xiaoming',  0, time '09:30', time '10:30', '業務部週會',         '3F 大會議室'),
        ('seed-mtg-w0-tue',  'emp-xiaoming',  1, time '14:00', time '15:30', '客戶拜訪：宏遠電子', '宏遠電子新竹廠'),
        ('seed-mtg-w0-wed',  'emp-xiaoming',  2, time '10:00', time '11:00', '報價審查會議',       '3F 小會議室'),
        ('seed-mtg-w0-thu',  'emp-xiaoming',  3, time '15:00', time '16:00', '產品教育訓練',       '線上會議'),
        ('seed-mtg-w0-fri',  'emp-xiaoming',  4, time '13:30', time '14:30', '一對一面談（林總）', '總經理室'),
        ('seed-mtg-w1-mon',  'emp-xiaoming',  7, time '09:30', time '10:30', '業務部週會',         '3F 大會議室'),
        ('seed-mtg-w1-tue',  'emp-xiaoming',  8, time '10:00', time '12:00', '客戶拜訪：聯合精密', '聯合精密台中廠'),
        ('seed-mtg-w1-wed1', 'emp-xiaoming',  9, time '10:00', time '11:30', '新產品說明會',       '2F 訓練教室'),
        ('seed-mtg-w1-wed2', 'emp-xiaoming',  9, time '13:00', time '14:00', '供應商午餐會報',     '1F 交誼廳'),
        ('seed-mtg-w1-wed3', 'emp-xiaoming',  9, time '16:00', time '17:00', '內部專案同步',       '線上會議'),
        ('seed-mtg-w1-thu1', 'emp-xiaoming', 10, time '09:00', time '10:00', '業務部晨會',         '3F 大會議室'),
        ('seed-mtg-w1-thu2', 'emp-xiaoming', 10, time '14:00', time '15:00', '報價審查會議',       '3F 小會議室'),
        ('seed-mtg-w1-fri',  'emp-xiaoming', 11, time '15:00', time '16:00', '月度業績檢討',       '3F 大會議室'),
        ('seed-mtg-hua-w1',  'emp-xiaohua',   9, time '14:00', time '15:00', '訂單對帳',           '線上會議')
     ) AS spec (id, owner_id, day, starts, ends, title, location);
