// Package names draws guest display names for the carriers whose rooms take
// guests by link.
//
// The list is ReFlux's own: every guest identity draws its own ordinary
// Russian first name, like the web client does, so joins do not look like a
// script under one fixed name. It is not olcRTC's dictionary (see the
// carriers' NOTICE.md: the ports take the wire flow, not the name lists).
package names

import (
	"crypto/rand"
	"math/big"
)

// guestNames are ordinary Russian first names from ReFlux's own list.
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
