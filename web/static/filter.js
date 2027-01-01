// 名前での絞り込み。隠した推しの選択も、そのまま保存される
const input = document.getElementById('filter');
const normalize = (text) => text.normalize('NFKC').toLowerCase().trim();
input.closest('.filter').hidden = false;
input.addEventListener('input', () => {
  for (const label of document.querySelectorAll('.members label')) {
    label.hidden = !normalize(label.textContent).includes(normalize(input.value));
  }
});
// 絞り込み中の Enter で、意図せず保存しない
input.addEventListener('keydown', (event) => {
  if (event.key === 'Enter') event.preventDefault();
});
