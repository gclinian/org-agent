-- 0002_seed_org: the demo organisation and its mock-channel accounts.
-- Idempotent: rows that already exist (possibly edited since) are kept.

-- Managers are inserted before their reports so manager_id always resolves.
INSERT INTO employees (id, name, aliases, role, title, department, email, manager_id) VALUES
    ('emp-boss',     '林志豪', ARRAY['老闆', '林總', '總經理'], 'boss',    '總經理',       '總經理室', 'boss@example.com',     NULL),
    ('emp-xiaoming', '王小明', ARRAY['小明', 'Ming'],           'staff',   '資深業務專員', '業務部',   'xiaoming@example.com', 'emp-boss'),
    ('emp-xiaohua',  '陳小華', ARRAY['小華'],                   'staff',   '業務助理',     '業務部',   'xiaohua@example.com',  'emp-boss'),
    ('emp-meiling',  '張美玲', ARRAY['美玲', '小美'],           'manager', '財務經理',     '財務部',   'meiling@example.com',  'emp-boss'),
    ('emp-ajie',     '李志傑', ARRAY['阿傑'],                   'staff',   '財務專員',     '財務部',   'ajie@example.com',     'emp-meiling')
ON CONFLICT DO NOTHING;

-- One account per employee on the mock channel, bound in directory order.
INSERT INTO employee_identities (channel_type, external_user_id, employee_id) VALUES
    ('mock', 'mock-boss',     'emp-boss'),
    ('mock', 'mock-xiaoming', 'emp-xiaoming'),
    ('mock', 'mock-xiaohua',  'emp-xiaohua'),
    ('mock', 'mock-meiling',  'emp-meiling'),
    ('mock', 'mock-ajie',     'emp-ajie')
ON CONFLICT DO NOTHING;
