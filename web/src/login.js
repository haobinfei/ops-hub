// 登录页：只做一件事——把邮箱密码换成会话 cookie，然后跳回 next。
// next 只接受站内相对路径，避免开放重定向。

const form = document.getElementById('login-form');
const errBox = document.getElementById('err');
const submit = document.getElementById('submit');

function showError(msg) {
  errBox.textContent = msg;
  errBox.classList.add('on');
}

function safeNext() {
  const raw = new URLSearchParams(location.search).get('next') || '/';
  if (!raw.startsWith('/') || raw.startsWith('//')) return '/';
  return raw;
}

form.addEventListener('submit', async (e) => {
  e.preventDefault();
  errBox.classList.remove('on');
  submit.disabled = true;
  submit.textContent = '登录中…';

  const payload = {
    email: document.getElementById('email').value.trim(),
    password: document.getElementById('password').value,
  };

  try {
    const res = await fetch('/api/v1/auth/login', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    if (res.ok) {
      location.replace(safeNext());
      return;
    }
    const body = await res.json().catch(() => ({}));
    if (res.status === 429) showError(body.error || '尝试过于频繁，请稍后再试');
    else if (res.status === 403) showError(body.error || '账号已停用');
    else showError(body.error || '登录失败');
  } catch (err) {
    showError('无法连接认证服务');
  } finally {
    submit.disabled = false;
    submit.textContent = '登录';
  }
});
