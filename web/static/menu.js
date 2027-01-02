// アカウントのメニューは、外側を押すか Esc で閉じる
const menu = document.querySelector('.menu');
document.addEventListener('pointerdown', (event) => {
  if (!menu.contains(event.target)) menu.open = false;
});
document.addEventListener('keydown', (event) => {
  if (event.key !== 'Escape' || !menu.open) return;
  menu.open = false;
  menu.querySelector('summary').focus();
});
// キーボードで外へ移った時も閉じる
menu.addEventListener('focusout', (event) => {
  if (event.relatedTarget && !menu.contains(event.relatedTarget)) menu.open = false;
});
