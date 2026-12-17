package fatigue

import (
	"math"

	"github.com/wod-strategist/api/internal/movement"
)

// Saturation and load-scaling constants shared across observation-based fatigue (v3).
const (
	SessionSaturationK   = 75.0  // Single-session 0-100 display saturation K
	ReadinessSaturationK = 120.0 // 7-day accumulated raw-stimulus saturation K

	MinLoadMultiplier = 0.65
	MaxLoadMultiplier = 1.40

	LoadBasisTotal        = "total"         // Barbell or single implement (Wallball, KB, Sandbag)
	LoadBasisPerImplement = "per_implement" // Dual implements (DB Box Step-up, DB Lunge, DB Thruster)
)

// MovementLoadProfile defines per-movement mechanical intensity and reference load.
type MovementLoadProfile struct {
	StrainPerRep float64
	StrainPerMin float64
	TimedOnly    bool
	RefKg        float64
	RefBasis     string
}

var defaultMovementLoadProfile = MovementLoadProfile{
	StrainPerRep: 0.65,
	StrainPerMin: 12.0,
	TimedOnly:    false,
	RefKg:        0.0,
	RefBasis:     LoadBasisTotal,
}

var movementProfileCatalog = map[string]MovementLoadProfile{
	// Tier 1: Low-load bodyweight
	"sit up":        {StrainPerRep: 0.30, StrainPerMin: 8.0},
	"abmat sit up":  {StrainPerRep: 0.30, StrainPerMin: 8.0},
	"air squat":     {StrainPerRep: 0.35, StrainPerMin: 8.0},
	"box step up":   {StrainPerRep: 0.45, StrainPerMin: 10.0},
	"box step over": {StrainPerRep: 0.45, StrainPerMin: 10.0},
	"lunge":         {StrainPerRep: 0.45, StrainPerMin: 10.0},
	"walking lunge": {StrainPerRep: 0.45, StrainPerMin: 10.0},
	"reverse lunge": {StrainPerRep: 0.45, StrainPerMin: 10.0},
	"single under":  {StrainPerRep: 0.07, StrainPerMin: 10.0},

	// Tier 2: Moderate bodyweight, plyo & wallball
	"push up":              {StrainPerRep: 0.65, StrainPerMin: 13.0},
	"box jump":             {StrainPerRep: 0.65, StrainPerMin: 14.0},
	"box jump over":        {StrainPerRep: 0.65, StrainPerMin: 14.0},
	"broad jump":           {StrainPerRep: 0.65, StrainPerMin: 14.0},
	"burpee":               {StrainPerRep: 0.65, StrainPerMin: 14.0},
	"jumping lunge":        {StrainPerRep: 0.65, StrainPerMin: 14.0},
	"double under":         {StrainPerRep: 0.12, StrainPerMin: 14.0},
	"crossover":            {StrainPerRep: 0.15, StrainPerMin: 14.0},
	"wallball shot":        {StrainPerRep: 0.65, StrainPerMin: 15.0, RefKg: 9.0, RefBasis: LoadBasisTotal},
	"wall ball":            {StrainPerRep: 0.65, StrainPerMin: 15.0, RefKg: 9.0, RefBasis: LoadBasisTotal},
	"banded broad jump":    {StrainPerRep: 0.75, StrainPerMin: 15.0},
	"bar facing burpee":    {StrainPerRep: 0.75, StrainPerMin: 15.0},
	"burpee over bar":      {StrainPerRep: 0.75, StrainPerMin: 15.0},
	"burpee box jump over": {StrainPerRep: 0.75, StrainPerMin: 15.0},
	"burpee broad jump":    {StrainPerRep: 0.75, StrainPerMin: 15.0},

	// Tier 3: High-load gymnastics
	"pull up":           {StrainPerRep: 0.95, StrainPerMin: 18.0},
	"toes to bar":       {StrainPerRep: 0.95, StrainPerMin: 18.0},
	"ghd sit up":        {StrainPerRep: 0.95, StrainPerMin: 18.0},
	"chest to bar":      {StrainPerRep: 1.10, StrainPerMin: 19.0},
	"ring dip":          {StrainPerRep: 1.10, StrainPerMin: 19.0},
	"wall walk":         {StrainPerRep: 1.10, StrainPerMin: 19.0},
	"handstand push up": {StrainPerRep: 1.25, StrainPerMin: 20.0},
	"bar muscle up":     {StrainPerRep: 1.25, StrainPerMin: 20.0},
	"ring muscle up":    {StrainPerRep: 1.25, StrainPerMin: 20.0},
	"rope climb":        {StrainPerRep: 1.25, StrainPerMin: 20.0},
	"pistol":            {StrainPerRep: 1.25, StrainPerMin: 20.0},

	// Tier 4: Dumbbell, kettlebell & weighted bodyweight
	"db box step up":                      {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db box step over":                    {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db lunge":                            {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db reverse lunge":                    {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db front rack lunge":                 {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db overhead lunge":                   {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db walking lunge":                    {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db front rack walking lunge":         {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db overhead walking lunge":           {StrainPerRep: 0.90, StrainPerMin: 14.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db press":                            {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db push press":                       {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db push jerk":                        {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db deadlift":                         {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db snatch":                           {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"dumbbell snatch":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"db power snatch":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"hang db snatch":                      {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"db hang power snatch":                {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"db squat snatch":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"db hang squat snatch":                {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kb swing":                            {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 24.0, RefBasis: LoadBasisTotal},
	"kettlebell swing":                    {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 24.0, RefBasis: LoadBasisTotal},
	"goblet lunge":                        {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"goblet walking lunge":                {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"plate ground to overhead":            {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kb snatch":                           {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kettlebell snatch":                   {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kb power snatch":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kettlebell power snatch":             {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kb hang power snatch":                {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kettlebell hang power snatch":        {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"goblet squat":                        {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kb goblet squat":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"kettlebell goblet squat":             {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"db goblet squat":                     {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"dumbbell goblet squat":               {StrainPerRep: 0.95, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"double kb snatch":                    {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell snatch":            {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb power snatch":              {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell power snatch":      {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb hang power snatch":         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell hang power snatch": {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb clean":                            {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kettlebell clean":                    {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb power clean":                      {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kettlebell power clean":              {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb hang power clean":                 {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kettlebell hang power clean":         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb clean":                     {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell clean":             {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb power clean":               {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell power clean":       {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb hang power clean":          {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell hang power clean":  {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb front squat":                      {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kettlebell front squat":              {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb front rack squat":                 {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kettlebell front rack squat":         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb front squat":               {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell front squat":       {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kb front rack squat":          {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"double kettlebell front rack squat":  {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db clean":                            {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db power clean":                      {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db hang clean":                       {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db hang power clean":                 {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db squat clean":                      {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db hang squat clean":                 {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db hang cluster":                     {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db clean and jerk":                   {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"hang db clean and jerk":              {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"db thruster":                         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"devil press":                         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"manmaker":                            {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb lunge":                            {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb front rack lunge":                 {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb overhead lunge":                   {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb walking lunge":                    {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb front rack walking lunge":         {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"kb overhead walking lunge":           {StrainPerRep: 1.10, StrainPerMin: 17.0, RefKg: 15.0, RefBasis: LoadBasisPerImplement},
	"weighted lunge":                      {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"weighted walking lunge":              {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"weighted box step up":                {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"weighted box step over":              {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"sandbag lunge":                       {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"sandbag walking lunge":               {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"sandbag box step up":                 {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},
	"sandbag box step over":               {StrainPerRep: 1.00, StrainPerMin: 15.0, RefKg: 20.0, RefBasis: LoadBasisTotal},

	// Tier 5: Barbell strength & power lifts
	"hang power clean":         {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"hang clean":               {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"muscle clean":             {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"hang muscle clean":        {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"hang power snatch":        {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"muscle snatch":            {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"hang muscle snatch":       {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"strict press":             {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"bench press":              {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"romanian deadlift":        {StrainPerRep: 1.20, StrainPerMin: 16.0, RefKg: 45.0, RefBasis: LoadBasisTotal},
	"deadlift":                 {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 80.0, RefBasis: LoadBasisTotal},
	"sumo deadlift high pull":  {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 80.0, RefBasis: LoadBasisTotal},
	"back squat":               {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"front squat":              {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"overhead squat":           {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"barbell lunge":            {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"back rack lunge":          {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"front rack lunge":         {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"overhead lunge":           {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"barbell walking lunge":    {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"back rack walking lunge":  {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"front rack walking lunge": {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"overhead walking lunge":   {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 60.0, RefBasis: LoadBasisTotal},
	"thruster":                 {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 43.0, RefBasis: LoadBasisTotal},
	"push press":               {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 43.0, RefBasis: LoadBasisTotal},
	"push jerk":                {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 43.0, RefBasis: LoadBasisTotal},
	"jerk":                     {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 43.0, RefBasis: LoadBasisTotal},
	"power clean":              {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 50.0, RefBasis: LoadBasisTotal},
	"power snatch":             {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 50.0, RefBasis: LoadBasisTotal},
	"snatch":                   {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 50.0, RefBasis: LoadBasisTotal},
	"clean":                    {StrainPerRep: 1.35, StrainPerMin: 18.0, RefKg: 50.0, RefBasis: LoadBasisTotal},
	"split jerk":               {StrainPerRep: 1.40, StrainPerMin: 18.0, RefKg: 50.0, RefBasis: LoadBasisTotal},

	// Tier 6: Full Olympic & complex barbell lifts
	"squat clean":               {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang squat clean":          {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"squat snatch":              {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang squat snatch":         {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"clean and jerk":            {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang clean and jerk":       {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"power clean and jerk":      {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang power clean and jerk": {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"squat clean and jerk":      {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang squat clean and jerk": {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"cluster":                   {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},
	"hang cluster":              {StrainPerRep: 1.65, StrainPerMin: 22.0, RefKg: 55.0, RefBasis: LoadBasisTotal},

	// Cardio / Timed
	"row":            {StrainPerMin: 11.0, TimedOnly: true},
	"run":            {StrainPerMin: 11.0, TimedOnly: true},
	"echo bike":      {StrainPerMin: 11.0, TimedOnly: true},
	"bike erg":       {StrainPerMin: 11.0, TimedOnly: true},
	"skierg":         {StrainPerMin: 11.0, TimedOnly: true},
	"shuttle run":    {StrainPerMin: 11.0, TimedOnly: true},
	"handstand walk": {StrainPerMin: 11.0, TimedOnly: true},
	"farmer's carry": {StrainPerMin: 11.0, TimedOnly: true, RefKg: 20.0, RefBasis: LoadBasisPerImplement},
	"banded run":     {StrainPerMin: 12.5, TimedOnly: true},
}

// SaturateMuscleScore maps accumulated strain onto a 0-100 scale via
// 100 * (1 - exp(-accumulatedStrain/saturationScale)), rounded to 1 decimal place.
func SaturateMuscleScore(accumulatedStrain, saturationScale float64) float64 {
	if !isFinitePositive(accumulatedStrain) || !isFinitePositive(saturationScale) {
		return 0.0
	}

	v := 100.0 * (1.0 - math.Exp(-accumulatedStrain/saturationScale))
	if v > 100.0 {
		v = 100.0
	}

	return math.Round(v*10) / 10
}

// GetMovementProfile returns the mechanical intensity tier and reference load
// for a movement name. Non-load movements return a zero MovementLoadProfile.
func GetMovementProfile(name string) MovementLoadProfile {
	rawKey := movement.NormalizeKey(name)
	canonicalName := name
	if canonical := movement.Canonical(name); canonical != "" {
		canonicalName = canonical
	}

	key := movement.NormalizeKey(canonicalName)

	if IsNonLoadMovement(rawKey) || IsNonLoadMovement(key) {
		return MovementLoadProfile{}
	}

	catalog, ok := movementProfileCatalog[key]
	if !ok {
		return defaultMovementLoadProfile
	}

	return catalog
}

func (profile MovementLoadProfile) referenceBasisKg(loadKg float64, basis string) float64 {
	if profile.RefBasis == LoadBasisPerImplement && basis == LoadBasisTotal {
		return loadKg / 2.0
	}
	return loadKg
}

// ComputeLoadFactor returns a clamped [0.65, 1.40] multiplier for an observed
// or confirmed external load relative to the movement's reference weight.
func ComputeLoadFactor(loadKg float64, basis string, profile MovementLoadProfile, profileWeightKg *float64) float64 {
	if !isFinitePositive(loadKg) || !isFinitePositive(profile.RefKg) {
		return 1.0
	}

	effectiveKg := profile.referenceBasisKg(loadKg, basis)
	multiplier := math.Sqrt(effectiveKg / profile.RefKg)

	if multiplier < MinLoadMultiplier {
		multiplier = MinLoadMultiplier
	}

	if multiplier > MaxLoadMultiplier {
		multiplier = MaxLoadMultiplier
	}

	return multiplier
}

func isFinitePositive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}
