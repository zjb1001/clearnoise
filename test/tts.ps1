Add-Type -AssemblyName System.Speech
$out = Join-Path $PSScriptRoot 'speech.wav'
$s = New-Object System.Speech.Synthesis.SpeechSynthesizer
$s.SetOutputToWaveFile($out)
$s.Rate = -1
$s.Volume = 100
$s.Speak("Hello. This is a test of the Clear Voice noise reduction service. The quick brown fox jumps over the lazy dog. Please keep only the human voice and remove the background noise.")
$s.Dispose()
Write-Output "WROTE $out"
