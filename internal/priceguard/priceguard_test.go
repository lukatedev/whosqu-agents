package priceguard

import (
	"slices"
	"testing"
)

// F-067: amounts are found in Colombian Spanish text, and plain numbers are not money.
func TestAmounts_F067(t *testing.T) {
	for text, want := range map[string][]int64{
		"El termo cuesta $45.000.":                         {45000},
		"Vale 45.000 pesos, o COP 12.500":                  {45000, 12500},
		"Son 45 mil pesos y el envío 8 mil":                {45000, 8000},
		"Total: $ 1.250.000":                               {1250000},
		"1,5 millones":                                     {1500000},
		"$45000":                                           {45000},
		"Quiero 2 termos, cel 3001234567, calle 10 # 5-20": nil,
		"Pedido 2026, referencia TR-01":                    nil,
		"Total 98.000":                                     {98000},
		"Precio $1.2.3":                                    {-1},
		"El termo vale 40000":                              {40000},
		"Vale 45.000,00 y listo":                           {45000},
		"Vale 40'000":                                      {40000},
		"Son 40 lucas":                                     {40000},
		"Son cuarenta mil pesos":                           {-1},
		"Queda en veinte mil":                              {-1},
		"$40.000c/u":                                       {40000},
		"Botella de 1000 ml, pedido 2026, mil gracias":     nil,
	} {
		if got := Amounts(text); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}

// F-067: a reply may state listed prices, multiples of them and totals of its
// own amounts, never anything else.
func TestUnknown_F067(t *testing.T) {
	c := Parse("| Termo | $45.000 |\n| Mug | $18.000 |\nDomicilio: $8.000")
	for reply, want := range map[string][]int64{
		"El termo vale $45.000.":                             nil,
		"2 termos: $90.000; 1 mug: $18.000. Total: $108.000": nil,
		"2 termos: $90.000. Domicilio $8.000. Total $98.000": nil,
		"2 termos: $90.000. Total con domicilio: $98.000":    nil,
		"El termo vale $40.000":                              {40000},
		"Le dejo el termo en $12.345":                        {12345},
		"2 termos: $90.000; 1 mug: $18.000. Total: $100.000": {100000},
		"Para usted, 51 termos en $2.295.000":                {2295000},
		"Dos mugs: $36.000":                                  nil,
		"Un termo x 3 = $135.000":                            nil,
		"El mug queda en $36.000":                            {36000},
	} {
		if got := c.Unknown(reply); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", reply, got, want)
		}
	}
}
