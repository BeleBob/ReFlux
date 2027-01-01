package vkteams

import (
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"time"
)

// guestNames are ordinary Russian first names from ReFlux's own list: every
// guest identity draws its own (GuestName), like the web client does, so
// joins do not look like a script under one fixed name. The list is our own,
// not olcRTC's dictionary (see NOTICE.md: the port takes the wire flow, not
// the name lists).
var guestNames = []string{
	"Артём", "Вячеслав", "Фёдор", "Матвей", "Тимофей", "Ярослав", "Лев", "Пётр",
	"Семён", "Руслан", "Марат", "Рустам", "Эдуард", "Арсений", "Георгий", "Захар",
	"Савелий", "Трофим", "Филипп", "Всеволод", "Богдан", "Кузьма", "Мирон", "Родион",
	"Тарас", "Яков", "Анатолий", "Валентин", "Геннадий", "Леонид", "Макар", "Назар",
	"Платон", "Ростислав", "Станислав", "Аркадий", "Игнат", "Альберт", "Агата", "Алиса",
	"Альбина", "Ангелина", "Арина", "Варвара", "Василиса", "Вероника", "Виолетта", "Галина",
	"Жанна", "Зинаида", "Зоя", "Инна", "Карина", "Кира", "Клавдия", "Кристина",
	"Лариса", "Лидия", "Лилия", "Любовь", "Людмила", "Маргарита", "Милана", "Мирослава",
	"Надежда", "Нина", "Оксана", "Пелагея", "Регина", "Римма", "Роза", "Снежана",
	"София", "Стелла", "Таисия", "Тамара", "Ульяна", "Эвелина", "Элеонора", "Элина",
	"Эльвира", "Юлиана", "Яна",
}

// GuestName draws a random ordinary first name for one guest identity.
func GuestName() string {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(guestNames))))
	if err != nil {
		return guestNames[0]
	}
	return guestNames[n.Int64()]
}

// randomToken returns a hex string of n random bytes for device and session
// uniqueness.
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i%len(b)] = byte(now >> (uint(i%8) * 8)) //nolint:gosec // fallback entropy only
		}
	}
	return hex.EncodeToString(b)
}

// uuidV4 is a lowercase random UUID, the shape the SDK sends as device_id.
func uuidV4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand.Read crashes the process instead
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
