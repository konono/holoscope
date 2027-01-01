// 名前での絞り込みと、選んだ人数の表示。隠した推しの選択も、そのまま保存される
const input = document.getElementById('filter');
const members = document.querySelector('.members');
const labels = [...members.querySelectorAll('label')];
// カタカナの名前は、ひらがなでも探せるようにする
const normalize = (text) => text.normalize('NFKC').toLowerCase().trim()
  .replace(/[ァ-ヶ]/g, (c) => String.fromCharCode(c.charCodeAt(0) - 0x60));
input.closest('.filter').hidden = false;
input.addEventListener('input', () => {
  for (const label of labels) label.hidden = !normalize(label.textContent).includes(normalize(input.value));
  document.getElementById('no-match').hidden = labels.some((label) => !label.hidden);
});
// 絞り込み中の Enter で、意図せず保存しない
input.addEventListener('keydown', (event) => {
  if (event.key === 'Enter') event.preventDefault();
});
const count = () => {
  document.getElementById('count').textContent = `${members.querySelectorAll('input:checked').length}人を選択中`;
};
members.addEventListener('change', count);
// 「戻る」で開いた時は、ブラウザが選択を復元した後に数える
window.addEventListener('pageshow', count);
