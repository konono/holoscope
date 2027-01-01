// 名前での絞り込み、箱推し（期・ユニットの全員を選ぶ）、選んだ人数の表示。隠した推しの選択も、そのまま保存される
const input = document.getElementById('filter');
const generations = [...document.querySelectorAll('.generation')];
const units = generations.filter((g) => g.querySelector('[data-box]')); // 公式チャンネルには箱推しがない
const labels = [...document.querySelectorAll('.members label')];
// カタカナの名前は、ひらがなでも探せるようにする
const normalize = (text) => text.normalize('NFKC').toLowerCase().trim()
  .replace(/[ァ-ヶ]/g, (c) => String.fromCharCode(c.charCodeAt(0) - 0x60));
// 期・ユニットの名前で探した時は、その全員を出す
const words = new Map(labels.map((label) => [label, normalize([label.textContent, label.dataset.search,
  label.closest('.generation').querySelector('legend').textContent,
  label.closest('.generation').querySelector('.generation-note b')?.textContent].join(' '))]));
input.closest('.filter').hidden = false;
input.addEventListener('input', () => {
  for (const label of labels) label.hidden = !words.get(label).includes(normalize(input.value));
  for (const g of generations) g.hidden = !g.querySelector('.members label:not([hidden])');
  document.getElementById('no-match').hidden = labels.some((label) => !label.hidden);
  // 一部だけ見えている時に、見えていない人まで選ばせない
  for (const g of units) g.querySelector('[data-box]').hidden = Boolean(g.querySelector('.members label[hidden]'));
});
// 絞り込み中の Enter で、意図せず保存しない
input.addEventListener('keydown', (event) => {
  if (event.key === 'Enter') event.preventDefault();
});
const boxes = (g) => [...g.querySelectorAll('.members input')];
// 兼任のメンバーは複数の欄に出る。どれかを変えたら、同じ人の欄をすべてそろえる
const all = boxes(document);
const set = (box, on) => {
  for (const same of all) if (same.value === box.value) same.checked = on;
};
const update = () => {
  const total = new Set(all.filter((box) => box.checked).map((box) => box.value)).size;
  document.getElementById('count').textContent = total ? `推し ${total}` : '推しを選んでください';
  for (const g of units) {
    g.querySelector('[data-box]').textContent = boxes(g).every((box) => box.checked) ? '全員はずす' : '箱推しする';
  }
};
for (const g of units) {
  const button = g.querySelector('[data-box]');
  button.hidden = false;
  button.addEventListener('click', () => {
    const on = !boxes(g).every((box) => box.checked);
    for (const box of boxes(g)) set(box, on);
    update();
  });
}
document.querySelector('form[action="/favorites"]').addEventListener('change', (event) => {
  if (event.target.name === 'channel') set(event.target, event.target.checked);
  update();
});
// 「戻る」で開いた時は、ブラウザが選択を復元した後に数える
window.addEventListener('pageshow', update);
